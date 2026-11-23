// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

type cqlMemoryConn struct {
	read    *bytes.Reader
	written bytes.Buffer
	closed  bool
}

func (c *cqlMemoryConn) Read(b []byte) (int, error)     { return c.read.Read(b) }
func (c *cqlMemoryConn) Write(b []byte) (int, error)    { return c.written.Write(b) }
func (c *cqlMemoryConn) Close() error                   { c.closed = true; return nil }
func (*cqlMemoryConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (*cqlMemoryConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (*cqlMemoryConn) SetDeadline(time.Time) error      { return nil }
func (*cqlMemoryConn) SetReadDeadline(time.Time) error  { return nil }
func (*cqlMemoryConn) SetWriteDeadline(time.Time) error { return nil }

func cqlTestFrame(version, flags, opcode byte, stream uint16, body []byte) []byte {
	frame := make([]byte, 9+len(body))
	frame[0], frame[1], frame[4] = version, flags, opcode
	binary.BigEndian.PutUint16(frame[2:4], stream)
	binary.BigEndian.PutUint32(frame[5:9], uint32(len(body)))
	copy(frame[9:], body)
	return frame
}

func cqlTestQuery(statement string) []byte {
	body := make([]byte, 4+len(statement))
	binary.BigEndian.PutUint32(body, uint32(len(statement)))
	copy(body[4:], statement)
	return cqlTestFrame(4, 0, 7, 17, body)
}

func cqlTestConn(fault *CQLFault, response []byte) (*cqlFaultConn, *cqlMemoryConn) {
	base := &cqlMemoryConn{read: bytes.NewReader(response)}
	return &cqlFaultConn{Conn: base, address: "127.0.0.1:9042", fault: fault, streams: make(map[uint16]bool)}, base
}

func TestCQLFaultLosesOnlyExactSuccessfulStreamOnce(t *testing.T) {
	const approved = "CREATE TABLE approved (id int PRIMARY KEY)"
	success := []byte{0, 0, 0, 5}
	for _, test := range []struct {
		name          string
		statement     string
		stream        uint16
		opcode, flags byte
		drop          bool
	}{
		{"matching_success", approved, 17, 8, 0, true},
		{"different_query", "CREATE TABLE other (id int PRIMARY KEY)", 17, 8, 0, false},
		{"different_stream", approved, 18, 8, 0, false},
		{"server_error", approved, 17, 0, 0, false},
		{"warning_not_silently_stripped", approved, 17, 8, 8, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			fault := &CQLFault{}
			fault.Arm(approved)
			response := cqlTestFrame(0x84, test.flags, test.opcode, test.stream, success)
			conn, base := cqlTestConn(fault, response)
			request := cqlTestQuery(test.statement)
			if n, err := conn.Write(request); err != nil || n != len(request) || !bytes.Equal(base.written.Bytes(), request) {
				t.Fatal("fault changed outgoing query")
			}
			got, err := io.ReadAll(conn)
			if test.drop {
				if err != nil || len(got) != 0 || !base.closed || fault.Count() != 1 || fault.DroppedOn() != "127.0.0.1:9042" {
					t.Fatal("complete actual success was not discarded exactly once")
				}
				select {
				case <-fault.Hit():
				default:
					t.Fatal("success discard did not publish hit")
				}
				second, again := cqlTestConn(fault, response)
				if _, err := second.Write(request); err != nil {
					t.Fatal(err)
				}
				got, err = io.ReadAll(second)
				if err != nil || !bytes.Equal(got, response) || again.closed || fault.Count() != 2 {
					t.Fatal("one-shot fault hid replay or discarded a second response")
				}
			} else {
				if err != nil || !bytes.Equal(got, response) || base.closed {
					t.Fatal("unrelated stream/server result was altered")
				}
				select {
				case <-fault.Hit():
					t.Fatal("unrelated result activated fault")
				default:
				}
			}
		})
	}
}

func TestCQLFaultBeforeWriteNeverForwardsCompleteQuery(t *testing.T) {
	const approved = "DROP TABLE approved"
	for _, fragmented := range []bool{false, true} {
		fault := &CQLFault{}
		fault.ArmBeforeWrite(approved)
		conn, base := cqlTestConn(fault, nil)
		request := cqlTestQuery(approved)
		if fragmented {
			if _, err := conn.Write(request[:5]); err != nil {
				t.Fatal(err)
			}
			request = request[5:]
		}
		if n, err := conn.Write(request); n != 0 || !errors.Is(err, io.EOF) || !base.closed || fault.Count() != 1 {
			t.Fatal("pre-dispatch fault did not close before complete write")
		}
		if base.written.Len() >= len(cqlTestQuery(approved)) {
			t.Fatal("pre-dispatch mode forwarded a complete approved QUERY")
		}
		select {
		case <-fault.Hit():
		default:
			t.Fatal("pre-dispatch close did not publish hit")
		}
	}
}

func TestCQLFaultObserveCountsWithoutChangingWire(t *testing.T) {
	const approved = "DROP TABLE approved"
	fault := &CQLFault{}
	fault.Observe(approved)
	response := cqlTestFrame(0x84, 0, 8, 17, []byte{0, 0, 0, 5})
	conn, base := cqlTestConn(fault, response)
	request := cqlTestQuery(approved)
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(base.written.Bytes(), request) || !bytes.Equal(got, response) || base.closed || fault.Count() != 1 {
		t.Fatal("observer changed actual query or response")
	}
	select {
	case <-fault.Hit():
		t.Fatal("observer reported an injected loss")
	default:
	}
}

func TestCQLFaultRejectsUnsupportedFramesAndForeignRoutes(t *testing.T) {
	for _, header := range [][]byte{cqlTestFrame(5, 0, 8, 17, nil), cqlTestFrame(0x84, 1, 8, 17, nil), cqlTestFrame(0x84, 0, 8, 17, nil)} {
		if header[0] == 0x84 && header[1] == 0 {
			binary.BigEndian.PutUint32(header[5:9], (8<<20)+1)
		}
		if _, err := cqlReadFrame(bytes.NewReader(header)); err == nil {
			t.Fatal("unsupported or unbounded frame admitted")
		}
	}
	if _, err := NewCQLRoutes([]string{"127.0.0.1:9042", "192.0.2.1:9042"}, nil); err == nil {
		t.Fatal("foreign fault route admitted")
	}
	routes, err := NewCQLRoutes([]string{"127.0.0.1:9042", "127.0.0.2:9042"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	routes.Block("127.0.0.1:9042")
	for _, address := range []string{"127.0.0.1:9042", "127.0.0.3:9042"} {
		if _, err := routes.DialContext(t.Context(), "tcp", address); err == nil {
			t.Fatal("blocked/unknown route reached networking")
		}
	}
}
