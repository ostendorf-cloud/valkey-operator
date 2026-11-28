// Copyright 2026 Simon Ostendorf
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer is a minimal RESP server. It records every command and answers it with OK, or with
// the handler set through respond, which returns one raw RESP reply. The client library sends HELLO,
// AUTH and PING on connect, so a test sets its handler after connecting.
type fakeServer struct {
	port int

	mu       sync.Mutex
	handler  func(args []string) string
	commands [][]string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address is %T, want *net.TCPAddr", listener.Addr())
	}
	server := &fakeServer{port: tcpAddr.Port}

	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return server
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	for {
		args, err := readCommand(reader)
		if err != nil {
			return
		}
		if _, err := io.WriteString(conn, s.reply(args)); err != nil {
			return
		}
	}
}

func (s *fakeServer) reply(args []string) string {
	switch strings.ToUpper(args[0]) {
	case "HELLO":
		return "%1\r\n+server\r\n+valkey\r\n"
	case "CLIENT":
		return "+OK\r\n"
	}

	s.mu.Lock()
	s.commands = append(s.commands, args)
	handler := s.handler
	s.mu.Unlock()

	if handler == nil {
		return "+OK\r\n"
	}
	return handler(args)
}

// respond sets the handler that answers the commands from now on.
func (s *fakeServer) respond(handler func(args []string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = handler
}

// received returns the commands seen so far, the ones sent on connect included.
func (s *fakeServer) received() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.commands...)
}

// readCommand reads one RESP array of bulk strings.
func readCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for range count {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "$")))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

// connect returns a client for the fake server, with the given credentials.
func (s *fakeServer) connect(t *testing.T, opts Options) *Client {
	t.Helper()

	opts.Host = "127.0.0.1"
	opts.Port = s.port
	if opts.Timeout == 0 {
		opts.Timeout = 2 * time.Second
	}
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New() against the fake server: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}
