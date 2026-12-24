package transport

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRawTCPSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	received := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b, _ := io.ReadAll(c)
		received <- b
	}()

	payload := bytes.Repeat([]byte("BROTHER-MFC465CN"), 1024)
	sender := &RawTCP{Address: ln.Addr().String(), DialTimeout: 2 * time.Second, IOTimeout: 5 * time.Second}
	n, err := sender.Send(context.Background(), payload, "test")
	if err != nil {
		t.Fatalf("RawTCP.Send failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("sent %d bytes, want %d", n, len(payload))
	}
	got := <-received
	if !bytes.Equal(got, payload) {
		t.Fatalf("received payload mismatch: len %d vs %d", len(got), len(payload))
	}
}

func TestLPDSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type lpdResult struct {
		queue   string
		control string
		data    []byte
		err     error
	}
	resCh := make(chan lpdResult, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		ack := func() { _, _ = c.Write([]byte{0}) }

		// Command 02 <queue>\n
		line, err := br.ReadString('\n')
		if err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		queue := strings.TrimSpace(line[1:])
		ack()

		// Control file: 02 <size> <name>\n
		cfHdr, err := br.ReadString('\n')
		if err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		cfSize, _ := strconv.Atoi(strings.Fields(cfHdr[1:])[0])
		ack()
		cfBuf := make([]byte, cfSize+1)
		if _, err := io.ReadFull(br, cfBuf); err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		ack()

		// Data file: 03 <size> <name>\n
		dfHdr, err := br.ReadString('\n')
		if err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		dfSize, _ := strconv.Atoi(strings.Fields(dfHdr[1:])[0])
		ack()
		dfBuf := make([]byte, dfSize+1)
		if _, err := io.ReadFull(br, dfBuf); err != nil {
			resCh <- lpdResult{err: err}
			return
		}
		ack()

		resCh <- lpdResult{
			queue:   queue,
			control: string(cfBuf[:cfSize]),
			data:    dfBuf[:dfSize],
		}
	}()

	payload := []byte("\x00\x00\x1b|\x01\x00\x09\x1b@hello-lpd\x0c\x1b@")
	sender := &LPD{Address: ln.Addr().String(), Queue: "BINARY_P1"}
	n, err := sender.Send(context.Background(), payload, "myjob.pdf")
	if err != nil {
		t.Fatalf("LPD.Send failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("sent %d bytes, want %d", n, len(payload))
	}
	res := <-resCh
	if res.err != nil {
		t.Fatalf("mock LPD server error: %v", res.err)
	}
	if res.queue != "BINARY_P1" {
		t.Fatalf("queue=%q, want BINARY_P1", res.queue)
	}
	if !bytes.Equal(res.data, payload) {
		t.Fatalf("data mismatch: %x vs %x", res.data, payload)
	}
}
