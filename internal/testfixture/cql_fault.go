// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// CQLFault drops one exact approved QUERY stream's successful schema response.
// It carries the real endpoint's uncompressed CQLv4 socket, without fabricating
// server errors or logging protocol payloads. ArmBeforeWrite is a distinct,
// explicit pre-dispatch mode. Count also exposes any forbidden replay.
type CQLFault struct {
	mu          sync.Mutex
	statement   string
	runs        int
	faulted     bool
	droppedOn   string
	hit         chan struct{}
	beforeWrite bool
	observeOnly bool
}

// Arm selects exact CQL for one after-success response loss.
func (f *CQLFault) Arm(statement string) {
	f.arm(statement, false, false)
}

// ArmBeforeWrite closes the exact QUERY's socket before forwarding its final
// bytes. Unlike Arm, this proves a claimed operation without a complete dispatch.
func (f *CQLFault) ArmBeforeWrite(statement string) {
	f.arm(statement, true, false)
}

// Observe counts exact QUERY attempts without discarding requests or responses.
func (f *CQLFault) Observe(statement string) {
	f.arm(statement, false, true)
}

func (f *CQLFault) arm(statement string, beforeWrite, observeOnly bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statement = statement
	f.runs = 0
	f.faulted = false
	f.droppedOn = ""
	f.hit = make(chan struct{})
	f.beforeWrite = beforeWrite
	f.observeOnly = observeOnly
}

// Count returns matching complete QUERY attempts observed by the wrapper.
func (f *CQLFault) Count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.runs }

// Hit closes only when the armed request or successful response is discarded.
func (f *CQLFault) Hit() <-chan struct{} { f.mu.Lock(); defer f.mu.Unlock(); return f.hit }

// DroppedOn identifies the owned endpoint whose request or response was lost.
func (f *CQLFault) DroppedOn() string { f.mu.Lock(); defer f.mu.Unlock(); return f.droppedOn }

type cqlFrame struct {
	header [9]byte
	body   []byte
}

func cqlReadFrame(r io.Reader) (cqlFrame, error) {
	var frame cqlFrame
	if _, err := io.ReadFull(r, frame.header[:]); err != nil {
		return frame, err
	}
	if frame.header[0]&0x7f != 4 || frame.header[1]&1 != 0 {
		return frame, errors.New("fixture requires uncompressed CQLv4")
	}
	n := binary.BigEndian.Uint32(frame.header[5:])
	if n > 8<<20 {
		return frame, errors.New("fixture CQL frame too large")
	}
	frame.body = make([]byte, int(n))
	_, err := io.ReadFull(r, frame.body)
	return frame, err
}

type cqlFaultConn struct {
	net.Conn
	address      string
	fault        *CQLFault
	writeMu      sync.Mutex
	writePending []byte
	streamsMu    sync.Mutex
	streams      map[uint16]bool
	readMu       sync.Mutex
	readPending  []byte
}

func (c *cqlFaultConn) Write(data []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(c.writePending)+len(data) > (8<<20)+9 {
		return 0, errors.New("fixture CQL request too large")
	}
	c.writePending = append(c.writePending, data...)
	for len(c.writePending) >= 9 {
		header := c.writePending[:9]
		if header[0]&0x7f != 4 || header[1]&1 != 0 {
			return 0, errors.New("fixture requires uncompressed CQLv4")
		}
		n := int(binary.BigEndian.Uint32(header[5:]))
		if n > 8<<20 {
			return 0, errors.New("fixture CQL request too large")
		}
		if len(c.writePending) < 9+n {
			break
		}
		body := c.writePending[9 : 9+n]
		if header[4] == 7 && header[1] == 0 && len(body) >= 4 {
			length := int(binary.BigEndian.Uint32(body[:4]))
			if length <= len(body)-4 {
				c.fault.mu.Lock()
				match := c.fault.statement != "" && string(body[4:4+length]) == c.fault.statement
				dropBeforeWrite := match && c.fault.beforeWrite && !c.fault.faulted
				if match {
					c.fault.runs++
				}
				if dropBeforeWrite {
					c.fault.faulted = true
					c.fault.droppedOn = c.address
					close(c.fault.hit)
				}
				c.fault.mu.Unlock()
				if dropBeforeWrite {
					_ = c.Close()
					return 0, io.EOF
				}
				if match {
					c.streamsMu.Lock()
					c.streams[binary.BigEndian.Uint16(header[2:4])] = true
					c.streamsMu.Unlock()
				}
			}
		}
		c.writePending = c.writePending[9+n:]
	}
	return c.Conn.Write(data)
}
func (c *cqlFaultConn) Read(data []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(data) == 0 {
		return 0, nil
	}
	if len(c.readPending) == 0 {
		frame, err := cqlReadFrame(c.Conn)
		if err != nil {
			return 0, err
		}
		stream := binary.BigEndian.Uint16(frame.header[2:4])
		c.streamsMu.Lock()
		matched := c.streams[stream]
		delete(c.streams, stream)
		c.streamsMu.Unlock()
		if matched && frame.header[4] == 8 && frame.header[1] == 0 && len(frame.body) >= 4 && binary.BigEndian.Uint32(frame.body[:4]) == 5 {
			c.fault.mu.Lock()
			drop := !c.fault.faulted && !c.fault.observeOnly
			if drop {
				c.fault.faulted = true
				c.fault.droppedOn = c.address
				close(c.fault.hit)
			}
			c.fault.mu.Unlock()
			if drop {
				_ = c.Close()
				return 0, io.EOF
			}
		}
		c.readPending = make([]byte, len(frame.header)+len(frame.body))
		copy(c.readPending, frame.header[:])
		copy(c.readPending[len(frame.header):], frame.body)
	}
	n := copy(data, c.readPending)
	c.readPending = c.readPending[n:]
	return n, nil
}

// CQLRoutes permits only the two owned loopback endpoints and can close a
// selected caller route without affecting either server.
type CQLRoutes struct {
	mu          sync.Mutex
	allowed     map[string]string
	blocked     map[string]bool
	connections map[string][]net.Conn
	fault       *CQLFault
}

// NewCQLRoutes validates the owned endpoints before creating a socket wrapper.
func NewCQLRoutes(addresses []string, fault *CQLFault) (*CQLRoutes, error) {
	allowed, err := CassandraAddresses(strings.Join(addresses, ","), "1")
	if err != nil || len(allowed) != 2 {
		return nil, errors.New("CQL fault routes require two distinct owned loopback endpoints")
	}
	r := &CQLRoutes{allowed: make(map[string]string), blocked: make(map[string]bool), connections: make(map[string][]net.Conn), fault: fault}
	for _, address := range allowed {
		r.allowed[address] = address
	}
	return r, nil
}

// DialContext opens only an admitted endpoint and attaches the scoped wire fault.
func (r *CQLRoutes) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	r.mu.Lock()
	target, allowed := r.allowed[address]
	blocked := r.blocked[address]
	r.mu.Unlock()
	if !allowed || blocked {
		return nil, errors.New("owned CQL client route unavailable")
	}
	c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, target)
	if err != nil {
		return nil, err
	}
	if r.fault != nil {
		c = &cqlFaultConn{Conn: c, address: address, fault: r.fault, streams: make(map[uint16]bool)}
	}
	r.mu.Lock()
	if r.blocked[address] {
		r.mu.Unlock()
		_ = c.Close()
		return nil, errors.New("owned CQL client route unavailable")
	}
	r.connections[address] = append(r.connections[address], c)
	r.mu.Unlock()
	return c, nil
}

// Block closes this caller's connections to one endpoint and refuses reconnects.
func (r *CQLRoutes) Block(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked[address] = true
	for _, c := range r.connections[address] {
		_ = c.Close()
	}
}
