package acceptance_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/internal/livewait"
)

// rawStreamServer answers every request on a unix socket by reading the request head and then calling
// reply on the raw connection, so a test can break the stream in ways net/http will not.
func rawStreamServer(t *testing.T, reply func(conn net.Conn)) client.Options {
	t.Helper()
	dir, err := os.MkdirTemp("", "k8")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				reply(conn)
			}()
		}
	}()
	return client.Options{Endpoint: "unix://" + sock, Clock: newFakeClock()}
}

const sseHead = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n"

func streamEnd(t *testing.T, opts client.Options) error {
	t.Helper()
	c, err := client.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
	defer cancel()
	evs, errs := c.Events(ctx, client.Cursor{})
	for range evs {
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		t.Fatal("event stream did not end")
		return nil
	}
}

// TestEventStreamReadErrorIsAnInterruption pins criterion 16: a read error on the event stream, here a
// malformed chunk standing in for a connection reset, is an interruption.
func TestEventStreamReadErrorIsAnInterruption(t *testing.T) {
	opts := rawStreamServer(t, func(conn net.Conn) {
		_, _ = io.WriteString(conn, sseHead+"zz\r\n")
	})
	err := streamEnd(t, opts)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("stream read error = %v, want errors.Is io.ErrUnexpectedEOF", err)
	}
}

// TestEventStreamLineLimitIsNotAnInterruption guards criterion 16: the line-size-limit error stays its
// own error.
func TestEventStreamLineLimitIsNotAnInterruption(t *testing.T) {
	opts := rawStreamServer(t, func(conn net.Conn) {
		_, _ = io.WriteString(conn, sseHead)
		chunk := strings.Repeat("a", 1<<16)
		for range 20 {
			if _, err := io.WriteString(conn, "10000\r\n"+chunk+"\r\n"); err != nil {
				return
			}
		}
	})
	err := streamEnd(t, opts)
	if err == nil {
		t.Fatal("want an error for an over-long line")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("line-limit error = %v, must not be io.ErrUnexpectedEOF", err)
	}
}
