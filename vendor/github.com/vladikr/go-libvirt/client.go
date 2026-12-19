package libvirt

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
)

const (
	headerBytes = 28

	typeCall       uint32 = 0
	typeReply      uint32 = 1
	typeMessage    uint32 = 2
	typeStream     uint32 = 3
	typeCallWithFD uint32 = 4

	statusOK       uint32 = 0
	statusError    uint32 = 1
	statusContinue uint32 = 2

	authNone uint32 = 0
)

type packet struct {
	proc    uint32
	kind    uint32
	serial  int32
	status  uint32
	payload []byte
}

// Client is one connection to virtqemud.
type Client struct {
	conn    net.Conn
	uri     string
	program uint32

	mu       sync.Mutex
	serial   int32
	waiters  map[int32]chan packet
	closed   bool
	events   chan Event
	done     chan struct{}
	readDone chan struct{}
}

// DialUnix connects to a virtqemud socket and opens uri, for example qemu:///system.
func DialUnix(path, uri string) (*Client, error) {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return nil, err
	}
	c, err := New(conn, uri)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

// New takes ownership of conn, completes the libvirt handshake, and opens uri.
func New(conn net.Conn, uri string) (*Client, error) {
	c := &Client{
		conn:     conn,
		uri:      uri,
		program:  Program,
		serial:   1,
		waiters:  map[int32]chan packet{},
		events:   make(chan Event, 32),
		done:     make(chan struct{}),
		readDone: make(chan struct{}),
	}
	go c.readLoop()
	if err := c.handshake(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// Events receives asynchronous messages. The channel is closed when the
// connection closes. A slow receiver drops events so a call cannot block on it.
func (c *Client) Events() <-chan Event { return c.events }

// Close closes the socket. It is safe to call more than once.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done)
	err := c.conn.Close()
	c.mu.Unlock()
	<-c.readDone
	return err
}

func (c *Client) handshake() error {
	payload, err := c.call(typeCall, procAuthList, nil, nil, false)
	if err != nil {
		return err
	}
	d := buf{b: payload}
	n, err := d.u32d()
	if err != nil {
		return err
	}
	sawNone := false
	for range n {
		kind, err := d.u32d()
		if err != nil {
			return err
		}
		if kind == authNone {
			sawNone = true
		}
	}
	if !sawNone {
		return fmt.Errorf("libvirt: socket did not offer AUTH_NONE")
	}
	var args buf
	args.optStr(&c.uri)
	args.u32(0)
	_, err = c.call(typeCall, procConnectOpen, args.b, nil, false)
	return err
}

// Connected reports whether the read loop is still running.
func (c *Client) Connected() bool {
	select {
	case <-c.readDone:
		return false
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *Client) call(kind, proc uint32, payload []byte, files []*os.File, stream bool) ([]byte, error) {
	return c.callOn(c.program, kind, proc, payload, files, stream)
}

func (c *Client) callOn(program, kind, proc uint32, payload []byte, files []*os.File, stream bool) ([]byte, error) {
	reply, extra, err := c.exchange(program, kind, proc, payload, files, stream)
	if err != nil {
		return nil, err
	}
	if stream {
		return append(reply, extra...), nil
	}
	return reply, nil
}

func (c *Client) exchange(program, kind, proc uint32, payload []byte, files []*os.File, stream bool) (reply, streamed []byte, err error) {
	serial, ch, err := c.begin(program, kind, proc, payload, files)
	if err != nil {
		return nil, nil, err
	}
	defer c.end(serial)

	first, ok := <-ch
	if !ok {
		return nil, nil, io.ErrClosedPipe
	}
	if first.status == statusError {
		return nil, nil, decodeError(first.payload)
	}
	if !stream {
		return first.payload, nil, nil
	}
	var image []byte
	for {
		pkt, ok := <-ch
		if !ok {
			return nil, nil, io.ErrClosedPipe
		}
		if pkt.kind != typeStream {
			return nil, nil, fmt.Errorf("libvirt: expected a stream packet, got type %d", pkt.kind)
		}
		if pkt.status == statusError {
			return nil, nil, decodeError(pkt.payload)
		}
		image = append(image, pkt.payload...)
		if pkt.status == statusOK {
			return first.payload, image, nil
		}
	}
}

func (c *Client) begin(program, kind, proc uint32, payload []byte, files []*os.File) (int32, chan packet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, nil, io.ErrClosedPipe
	}
	serial := c.serial
	c.serial++
	ch := make(chan packet, 8)
	c.waiters[serial] = ch
	if err := writePacket(c.conn, program, kind, proc, serial, statusOK, payload, files); err != nil {
		delete(c.waiters, serial)
		return 0, nil, err
	}
	return serial, ch, nil
}

func (c *Client) end(serial int32) {
	c.mu.Lock()
	delete(c.waiters, serial)
	c.mu.Unlock()
}

func (c *Client) readLoop() {
	defer close(c.readDone)
	defer close(c.events)
	for {
		pkt, err := readPacket(c.conn)
		if err != nil {
			c.failWaiters()
			return
		}
		if pkt.kind == typeMessage {
			ev, err := decodeEvent(pkt.proc, pkt.payload)
			if err != nil {
				continue
			}
			select {
			case c.events <- ev:
			default:
			}
			continue
		}
		c.mu.Lock()
		ch := c.waiters[pkt.serial]
		c.mu.Unlock()
		if ch == nil {
			continue
		}
		select {
		case ch <- pkt:
		case <-c.done:
			return
		}
	}
}

func (c *Client) failWaiters() {
	c.mu.Lock()
	waiters := c.waiters
	c.waiters = map[int32]chan packet{}
	c.mu.Unlock()
	for _, ch := range waiters {
		close(ch)
	}
}

func writePacket(conn net.Conn, program, kind, proc uint32, serial int32, status uint32, payload []byte, files []*os.File) error {
	if len(files) > 0 {
		kind = typeCallWithFD
	}
	length := headerBytes + len(payload)
	frame := make([]byte, length)
	binary.BigEndian.PutUint32(frame[0:4], uint32(length))
	binary.BigEndian.PutUint32(frame[4:8], program)
	binary.BigEndian.PutUint32(frame[8:12], Version)
	binary.BigEndian.PutUint32(frame[12:16], proc)
	binary.BigEndian.PutUint32(frame[16:20], kind)
	binary.BigEndian.PutUint32(frame[20:24], uint32(serial))
	binary.BigEndian.PutUint32(frame[24:28], status)
	copy(frame[28:], payload)
	if len(files) == 0 {
		_, err := conn.Write(frame)
		return err
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("libvirt: file descriptors require a unix connection")
	}
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	_, _, err := uc.WriteMsgUnix(frame, syscall.UnixRights(fds...), nil)
	return err
}

func readPacket(r io.Reader) (packet, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return packet{}, err
	}
	length := binary.BigEndian.Uint32(lenBuf[:])
	if length < headerBytes {
		return packet{}, fmt.Errorf("libvirt: short packet length %d", length)
	}
	rest := make([]byte, length-4)
	if _, err := io.ReadFull(r, rest); err != nil {
		return packet{}, err
	}
	return packet{
		proc:    binary.BigEndian.Uint32(rest[8:12]),
		kind:    binary.BigEndian.Uint32(rest[12:16]),
		serial:  int32(binary.BigEndian.Uint32(rest[16:20])),
		status:  binary.BigEndian.Uint32(rest[20:24]),
		payload: rest[24:],
	}, nil
}

func decodeError(payload []byte) error {
	d := buf{b: payload}
	code, err := d.i32d()
	if err != nil {
		return err
	}
	if _, err := d.i32d(); err != nil {
		return err
	}
	message, _, err := d.optStrd()
	if err != nil {
		return &Error{Code: code}
	}
	return &Error{Code: code, Message: message}
}
