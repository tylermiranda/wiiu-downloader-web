package wiiload

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const (
	DefaultPort = 4299
	dialTimeout = 5 * time.Second
	sendTimeout = 30 * time.Second
)

// SendFile reads a .wuhb/.rpx/.wps file from disk and pushes it to Aroma's
// wiiload_plugin (TCP port 4299) using the HAXX v0.5 zlib-compressed wire protocol.
//
// IMPORTANT: Never open and close TCP 4299 just to ping — wiiload_plugin treats
// any empty connection as RECV_ERROR and displays an error toast on the Wii U TV.
func SendFile(ctx context.Context, host string, port int, filePath string) error {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read homebrew binary %s: %w", filePath, err)
	}
	return SendBytes(ctx, host, port, raw)
}

// SendBytes pushes raw .wuhb/.rpx bytes over the wiiload v0.5 protocol.
func SendBytes(ctx context.Context, host string, port int, payload []byte) error {
	if len(payload) == 0 {
		return fmt.Errorf("empty wiiload payload")
	}
	if port <= 0 {
		port = DefaultPort
	}

	var compBuf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&compBuf, zlib.BestSpeed)
	if err != nil {
		return fmt.Errorf("init zlib: %w", err)
	}
	if _, err := zw.Write(payload); err != nil {
		_ = zw.Close()
		return fmt.Errorf("compress payload: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finish zlib: %w", err)
	}
	compressed := compBuf.Bytes()

	// Build 16-byte wiiload v0.5 header (big-endian for Wii U PowerPC):
	//   [0..3]  "HAXX"
	//   [4]     0x00 (major version)
	//   [5]     0x05 (minor version > 4 -> compressed protocol)
	//   [6..7]  0x0000 (args length)
	//   [8..11] uint32 compressed size
	//   [12..15] uint32 uncompressed size
	var header [16]byte
	copy(header[0:4], "HAXX")
	header[4] = 0
	header[5] = 5
	binary.BigEndian.PutUint16(header[6:8], 0)
	binary.BigEndian.PutUint32(header[8:12], uint32(len(compressed)))
	binary.BigEndian.PutUint32(header[12:16], uint32(len(payload)))

	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	dialer := &net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return fmt.Errorf("connect wiiload %s: %w", addr, err)
	}
	defer conn.Close()

	_ = conn.SetWriteDeadline(time.Now().Add(sendTimeout))
	if _, err := conn.Write(header[:]); err != nil {
		return fmt.Errorf("write wiiload header: %w", err)
	}
	if _, err := io.Copy(conn, bytes.NewReader(compressed)); err != nil {
		return fmt.Errorf("write wiiload payload: %w", err)
	}
	return nil
}
