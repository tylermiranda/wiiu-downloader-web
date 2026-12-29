package wiiload

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
)

func TestSendBytesMatchesWiiloadPluginProtocol(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	received := make(chan []byte, 1)
	errCh := make(chan error, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()

		var hdr [16]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			errCh <- err
			return
		}
		if string(hdr[0:4]) != "HAXX" || hdr[4] != 0 || hdr[5] != 5 {
			t.Errorf("bad header magic/ver: %x", hdr[:8])
		}
		compLen := binary.BigEndian.Uint32(hdr[8:12])
		uncLen := binary.BigEndian.Uint32(hdr[12:16])

		comp := make([]byte, compLen)
		if _, err := io.ReadFull(conn, comp); err != nil {
			errCh <- err
			return
		}
		zr, err := zlib.NewReader(bytes.NewReader(comp))
		if err != nil {
			errCh <- err
			return
		}
		defer zr.Close()
		out, err := io.ReadAll(zr)
		if err != nil {
			errCh <- err
			return
		}
		if uint32(len(out)) != uncLen {
			t.Errorf("uncompressed len=%d want %d", len(out), uncLen)
		}
		received <- out
	}()

	want := append([]byte("WUHB"), bytes.Repeat([]byte("WIIU-PAYLOAD-TEST-"), 512)...)
	port := ln.Addr().(*net.TCPAddr).Port
	if err := SendBytes(context.Background(), "127.0.0.1", port, want); err != nil {
		t.Fatalf("SendBytes: %v", err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("server error: %v", err)
	case got := <-received:
		if !bytes.Equal(got, want) {
			t.Fatalf("payload mismatch: got %d bytes, want %d bytes", len(got), len(want))
		}
	}
}
