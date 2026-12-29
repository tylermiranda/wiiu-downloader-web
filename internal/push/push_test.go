package push

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

func makeDummySubscription(t *testing.T, endpoint string) store.PushSubscription {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate p256 key: %v", err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return store.PushSubscription{
		Endpoint:  endpoint,
		P256DH:    base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		Auth:      base64.RawURLEncoding.EncodeToString(auth),
		UserAgent: "test-agent",
	}
}

func TestPushServiceVAPIDDeliveryAndPruning(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "push.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	svc, err := NewService(st)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if len(svc.PublicKey()) < 40 {
		t.Fatalf("expected valid VAPID public key, got %q", svc.PublicKey())
	}

	// Reloading service must reuse persisted VAPID keys.
	svc2, err := NewService(st)
	if err != nil {
		t.Fatalf("NewService reload: %v", err)
	}
	if svc2.PublicKey() != svc.PublicKey() {
		t.Fatalf("expected persisted VAPID public key to match across reloads")
	}

	var okCalls int32
	var goneCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			atomic.AddInt32(&okCalls, 1)
			if r.Header.Get("Authorization") == "" || r.Header.Get("Content-Encoding") == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.URL.Path == "/gone" {
			atomic.AddInt32(&goneCalls, 1)
			w.WriteHeader(http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if err := st.UpsertPushSubscription(makeDummySubscription(t, srv.URL+"/ok")); err != nil {
		t.Fatalf("UpsertPushSubscription ok: %v", err)
	}
	if err := st.UpsertPushSubscription(makeDummySubscription(t, srv.URL+"/gone")); err != nil {
		t.Fatalf("UpsertPushSubscription gone: %v", err)
	}

	// Enqueue an install_done event and drain outbox.
	if err := st.EnqueueNotification("install_done", "Installed", "Mario Kart 8 installed to USB", "install-1", "/#library"); err != nil {
		t.Fatalf("EnqueueNotification: %v", err)
	}
	svc.DrainOnce(context.Background())

	if atomic.LoadInt32(&okCalls) != 1 || atomic.LoadInt32(&goneCalls) != 1 {
		t.Fatalf("expected 1 ok and 1 gone push attempt, got ok=%d gone=%d", okCalls, goneCalls)
	}

	// Expired 410 subscription must have been pruned automatically.
	subs, err := st.ListPushSubscriptions()
	if err != nil || len(subs) != 1 || subs[0].Endpoint != srv.URL+"/ok" {
		t.Fatalf("expected 410 subscription pruned leaving only /ok, got %+v err=%v", subs, err)
	}

	// SendTest delivers to remaining live device.
	sent, failed, err := svc.SendTest(context.Background())
	if err != nil || sent != 1 || failed != 0 {
		t.Fatalf("SendTest unexpected result: sent=%d failed=%d err=%v", sent, failed, err)
	}
	if atomic.LoadInt32(&okCalls) != 2 {
		t.Fatalf("expected 2 total ok deliveries after SendTest, got %d", okCalls)
	}
}

func TestPushVAPIDSubjectRejectsDotLocalForAppleAPNs(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "apple_vapid.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// Seed an existing DB with a legacy .local subject (upgrade scenario).
	svcInit, err := NewService(st)
	if err != nil {
		t.Fatalf("NewService init: %v", err)
	}
	origKeys, _, _ := st.GetVAPIDKeys()
	origKeys.Subject = "mailto:wiiu-downloader@home.local"
	_ = st.SaveVAPIDKeys(origKeys)

	// Reload service — must keep exact same keypair while migrating .local subject to a public domain.
	svc, err := NewService(st)
	if err != nil {
		t.Fatalf("NewService reload: %v", err)
	}
	if svc.PublicKey() != svcInit.PublicKey() {
		t.Fatalf("expected VAPID keypair preserved during subject migration")
	}

	var gotSub string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		// Format: "vapid t=<header>.<payload>.<sig>, k=<pub>"
		_, rest, ok := strings.Cut(auth, "t=")
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		tok, _, _ := strings.Cut(rest, ",")
		parts := strings.Split(tok, ".")
		if len(parts) < 2 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var claims map[string]any
		_ = json.Unmarshal(rawClaims, &claims)
		gotSub, _ = claims["sub"].(string)
		if strings.HasSuffix(gotSub, ".local") || strings.Contains(gotSub, "localhost") || gotSub == "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"reason":"BadJwtToken"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	_ = st.UpsertPushSubscription(makeDummySubscription(t, srv.URL+"/apple"))
	sent, failed, err := svc.SendTest(context.Background())
	if err != nil || sent != 1 || failed != 0 {
		t.Fatalf("expected Apple-compatible VAPID sub to succeed; got sub=%q sent=%d failed=%d err=%v", gotSub, sent, failed, err)
	}
}
