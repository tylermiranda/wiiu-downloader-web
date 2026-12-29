package catalog

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	wiiudownloader "github.com/Xpl0itU/WiiUDownloader"
)

const (
	TitleDBURL      = "https://napi.v10lator.de/db?t=go"
	TitleDBUA       = "NUSspliBuilder/2.2"
	MinTitleDBBytes = 100_000
)

// ParseTitleDBGo parses the Go-formatted title database produced by napi.v10lator.de/db?t=go.
func ParseTitleDBGo(src []byte) ([]wiiudownloader.TitleEntry, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "db.go", src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse title db go source: %w", err)
	}

	var entries []wiiudownloader.TitleEntry

	ast.Inspect(file, func(n ast.Node) bool {
		comp, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		arrType, ok := comp.Type.(*ast.ArrayType)
		if !ok {
			return true
		}
		ident, ok := arrType.Elt.(*ast.Ident)
		if !ok || ident.Name != "TitleEntry" {
			return true
		}

		for _, elt := range comp.Elts {
			item, ok := elt.(*ast.CompositeLit)
			if !ok {
				continue
			}
			entry, ok := parseTitleEntryLit(item)
			if !ok {
				continue
			}
			entries = append(entries, entry)
		}
		return false
	})

	if len(entries) == 0 {
		return nil, errors.New("no TitleEntry elements found in Go source")
	}
	return entries, nil
}

func parseTitleEntryLit(lit *ast.CompositeLit) (wiiudownloader.TitleEntry, bool) {
	entry := wiiudownloader.TitleEntry{
		Version: wiiudownloader.VersionLatest,
	}
	hasID := false
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		keyIdent, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		basic, ok := kv.Value.(*ast.BasicLit)
		if !ok {
			continue
		}
		switch keyIdent.Name {
		case "Name":
			if s, err := strconv.Unquote(basic.Value); err == nil {
				entry.Name = s
			}
		case "TitleID":
			if v, err := strconv.ParseUint(basic.Value, 0, 64); err == nil {
				entry.TitleID = v
				hasID = true
			}
		case "Region":
			if v, err := strconv.ParseUint(basic.Value, 0, 8); err == nil {
				entry.Region = uint8(v)
			}
		case "Key":
			if v, err := strconv.ParseUint(basic.Value, 0, 8); err == nil {
				entry.Key = uint8(v)
			}
		case "Category":
			if v, err := strconv.ParseUint(basic.Value, 0, 8); err == nil {
				entry.Category = uint8(v)
			}
		case "Version":
			if v, err := strconv.ParseInt(basic.Value, 0, 64); err == nil {
				entry.Version = int(v)
			}
		}
	}
	return entry, hasID
}

// FetchRemoteTitleDB downloads the latest Title DB from napi.v10lator.de using
// IPv4 + HTTP/1.1. Prefers curl when available because napi.v10lator.de drops
// certain Go/LibreSSL TLS handshakes (same workaround as upstream scripts/fetch-db.sh).
func FetchRemoteTitleDB(ctx context.Context) ([]wiiudownloader.TitleEntry, error) {
	if curlBin, err := exec.LookPath("curl"); err == nil {
		if body, curlErr := fetchTitleDBViaCurl(ctx, curlBin); curlErr == nil {
			if entries, parseErr := ParseTitleDBGo(body); parseErr == nil {
				return entries, nil
			}
		}
	}

	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 15 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		ForceAttemptHTTP2: false,
		TLSNextProto:      make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   45 * time.Second,
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, TitleDBURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", TitleDBUA)
		req.Header.Set("Accept", "*/*")

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()

		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("upstream status %d", resp.StatusCode)
			continue
		}
		if len(body) < MinTitleDBBytes || !strings.Contains(string(body), "TitleEntry") {
			lastErr = fmt.Errorf("unexpected truncated DB response (%d bytes)", len(body))
			continue
		}

		entries, parseErr := ParseTitleDBGo(body)
		if parseErr != nil {
			lastErr = parseErr
			continue
		}
		return entries, nil
	}
	return nil, fmt.Errorf("failed fetching title DB after retries: %w", lastErr)
}

func fetchTitleDBViaCurl(ctx context.Context, curlBin string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}
		cmd := exec.CommandContext(ctx, curlBin,
			"-4", "--http1.1", "-fsSL", "--compressed",
			"--max-time", "30",
			"-H", "User-Agent: "+TitleDBUA,
			TitleDBURL,
		)
		out, err := cmd.Output()
		if err != nil {
			lastErr = err
			continue
		}
		if len(out) < MinTitleDBBytes || !strings.Contains(string(out), "TitleEntry") {
			lastErr = fmt.Errorf("truncated curl DB response (%d bytes)", len(out))
			continue
		}
		return out, nil
	}
	return nil, lastErr
}
