// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// This fixture wrapper carries the real endpoint's uncompressed CQLv4 socket.
// It loses only the exact approved QUERY stream's successful SCHEMA_CHANGE
// response, after the complete real response has arrived. No query error is
// fabricated, and no protocol payload or approval token is logged or persisted.
type nativeCQLFault struct {
	mu        sync.Mutex
	statement string
	runs      int
	faulted   bool
	droppedOn string
	hit       chan struct{}
}

func (f *nativeCQLFault) arm(statement string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statement = statement
	f.runs = 0
	f.faulted = false
	f.droppedOn = ""
	f.hit = make(chan struct{})
}
func (f *nativeCQLFault) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.runs }

type nativeCQLFrame struct {
	header [9]byte
	body   []byte
}

func nativeCQLReadFrame(r io.Reader) (nativeCQLFrame, error) {
	var frame nativeCQLFrame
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

type nativeCQLFaultConn struct {
	net.Conn
	address      string
	fault        *nativeCQLFault
	writeMu      sync.Mutex
	writePending []byte
	streamsMu    sync.Mutex
	streams      map[uint16]bool
	readMu       sync.Mutex
	readPending  []byte
}

func (c *nativeCQLFaultConn) Write(data []byte) (int, error) {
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
				if match {
					c.fault.runs++
				}
				c.fault.mu.Unlock()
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
func (c *nativeCQLFaultConn) Read(data []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(data) == 0 {
		return 0, nil
	}
	if len(c.readPending) == 0 {
		frame, err := nativeCQLReadFrame(c.Conn)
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
			drop := !c.fault.faulted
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

type nativeCQLRoutes struct {
	mu          sync.Mutex
	allowed     map[string]string
	blocked     map[string]bool
	connections map[string][]net.Conn
	fault       *nativeCQLFault
}

func nativeCQLNewRoutes(addresses []string) *nativeCQLRoutes {
	r := &nativeCQLRoutes{allowed: make(map[string]string), blocked: make(map[string]bool), connections: make(map[string][]net.Conn)}
	for _, address := range addresses {
		r.allowed[address] = address
	}
	return r
}
func (r *nativeCQLRoutes) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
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
		c = &nativeCQLFaultConn{Conn: c, address: address, fault: r.fault, streams: make(map[uint16]bool)}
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
func (r *nativeCQLRoutes) block(address string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked[address] = true
	for _, c := range r.connections[address] {
		_ = c.Close()
	}
}
