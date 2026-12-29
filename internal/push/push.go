package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	"github.com/tylermiranda/wiiu-downloader-web/internal/store"
)

const defaultVAPIDSubject = "https://github.com/tylermiranda/wiiu-downloader-web"

func resolveVAPIDSubject() string {
	if env := strings.TrimSpace(os.Getenv("VAPID_SUBJECT")); env != "" {
		return env
	}
	return defaultVAPIDSubject
}

// Payload is the JSON body delivered to the browser Service Worker push handler.
type Payload struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	Tag       string `json:"tag,omitempty"`
	URL       string `json:"url,omitempty"`
	EventType string `json:"event_type,omitempty"`
}

// Service manages VAPID keys and delivers queued Web Push notifications from SQLite.
type Service struct {
	store      *store.Store
	keys       store.VAPIDKeys
	httpClient *http.Client
	notifyCh   chan struct{}

	mu sync.Mutex
}

// NewService loads or generates persistent VAPID keys in SQLite.
func NewService(st *store.Store) (*Service, error) {
	keys, ok, err := st.GetVAPIDKeys()
	if err != nil {
		return nil, fmt.Errorf("load vapid keys: %w", err)
	}
	targetSub := resolveVAPIDSubject()
	if !ok || keys.PublicKey == "" || keys.PrivateKey == "" {
		priv, pub, err := webpush.GenerateVAPIDKeys()
		if err != nil {
			return nil, fmt.Errorf("generate vapid keys: %w", err)
		}
		keys = store.VAPIDKeys{
			PublicKey:  pub,
			PrivateKey: priv,
			Subject:    targetSub,
		}
		if err := st.SaveVAPIDKeys(keys); err != nil {
			return nil, fmt.Errorf("save vapid keys: %w", err)
		}
		log.Printf("[push] generated and persisted new VAPID keypair")
	}
	lowerSub := strings.ToLower(strings.TrimSpace(keys.Subject))
	envOverride := strings.TrimSpace(os.Getenv("VAPID_SUBJECT"))
	if envOverride != "" && keys.Subject != envOverride {
		keys.Subject = envOverride
		if err := st.SaveVAPIDKeys(keys); err != nil {
			log.Printf("[push] warning updating vapid subject from VAPID_SUBJECT: %v", err)
		} else {
			log.Printf("[push] updated VAPID subject from VAPID_SUBJECT env")
		}
	} else if lowerSub == "" || strings.HasSuffix(lowerSub, ".local") || strings.Contains(lowerSub, "localhost") {
		keys.Subject = targetSub
		if err := st.SaveVAPIDKeys(keys); err != nil {
			log.Printf("[push] warning updating vapid subject: %v", err)
		} else {
			log.Printf("[push] updated VAPID subject to Apple-compatible %s", keys.Subject)
		}
	}

	return &Service{
		store: st,
		keys:  keys,
		httpClient: &http.Client{
			Timeout: 12 * time.Second,
		},
		notifyCh: make(chan struct{}, 1),
	}, nil
}

// PublicKey returns the base64url-encoded VAPID public key for browser PushManager.subscribe().
func (s *Service) PublicKey() string {
	return s.keys.PublicKey
}

// Notify wakes up the background outbox drainer immediately.
func (s *Service) Notify() {
	select {
	case s.notifyCh <- struct{}{}:
	default:
	}
}

// Start runs the background notification outbox drainer until ctx is cancelled.
func (s *Service) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		for {
			s.DrainOnce(ctx)
			select {
			case <-ctx.Done():
				return
			case <-s.notifyCh:
			case <-ticker.C:
			}
		}
	}()
}

// DrainOnce processes all currently unsent notification_events in SQLite.
func (s *Service) DrainOnce(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()

	events, err := s.store.ListUnsentNotifications(20)
	if err != nil || len(events) == 0 {
		return
	}
	cfg, _ := s.store.GetSettings()
	subs, err := s.store.ListPushSubscriptions()
	if err != nil {
		return
	}

	for _, ev := range events {
		if ctx.Err() != nil {
			return
		}
		if len(subs) > 0 && eventAllowed(ev.EventType, cfg) {
			p := Payload{
				Title:     ev.Title,
				Body:      ev.Body,
				Tag:       ev.Tag,
				URL:       ev.URL,
				EventType: ev.EventType,
			}
			_, _, _ = s.sendToAll(ctx, p, subs)
			// Refresh subscriptions in case any expired 404/410 entries were pruned.
			if refreshed, err := s.store.ListPushSubscriptions(); err == nil {
				subs = refreshed
			}
		}
		_ = s.store.MarkNotificationSent(ev.ID)
	}
}

// SendTest immediately dispatches a test push notification to all subscribed devices.
func (s *Service) SendTest(ctx context.Context) (sent int, failed int, err error) {
	subs, err := s.store.ListPushSubscriptions()
	if err != nil {
		return 0, 0, err
	}
	if len(subs) == 0 {
		return 0, 0, errors.New("no subscribed devices yet — tap Enable Push Notifications first")
	}
	p := Payload{
		Title:     "Wii U Downloader",
		Body:      "Push notifications are active! You'll get alerts when downloads, FTP transfers, and USB installs finish.",
		Tag:       "wiiu-dl-test",
		URL:       "/#library",
		EventType: "test",
	}
	sent, failed, lastErr := s.sendToAll(ctx, p, subs)
	if sent == 0 && failed > 0 {
		if lastErr != "" {
			return 0, failed, fmt.Errorf("push delivery failed for %d device(s): %s", failed, lastErr)
		}
		return 0, failed, fmt.Errorf("push delivery failed for %d device(s)", failed)
	}
	return sent, failed, nil
}

func (s *Service) sendToAll(ctx context.Context, payload Payload, subs []store.PushSubscription) (sent int, failed int, lastErr string) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, len(subs), err.Error()
	}
	for _, sub := range subs {
		if ctx.Err() != nil {
			return sent, failed, ctx.Err().Error()
		}
		wpSub := &webpush.Subscription{
			Endpoint: sub.Endpoint,
			Keys: webpush.Keys{
				P256dh: sub.P256DH,
				Auth:   sub.Auth,
			},
		}
		opts := &webpush.Options{
			Subscriber:      strings.TrimPrefix(s.keys.Subject, "mailto:"),
			VAPIDPublicKey:  s.keys.PublicKey,
			VAPIDPrivateKey: s.keys.PrivateKey,
			TTL:             3600,
			Urgency:         webpush.UrgencyNormal,
			HTTPClient:      s.httpClient,
		}
		resp, err := webpush.SendNotificationWithContext(ctx, raw, wpSub, opts)
		if err != nil {
			log.Printf("[push] delivery error (%s): %v", truncateEndpoint(sub.Endpoint), err)
			lastErr = err.Error()
			failed++
			continue
		}
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		bodyText := strings.TrimSpace(string(bodyBytes))

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			sent++
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
			log.Printf("[push] pruning expired subscription (%d): %s", resp.StatusCode, truncateEndpoint(sub.Endpoint))
			_ = s.store.DeletePushSubscription(sub.Endpoint)
			lastErr = fmt.Sprintf("HTTP %d (subscription expired)", resp.StatusCode)
			failed++
			continue
		}
		if bodyText != "" {
			log.Printf("[push] push service returned HTTP %d (%s) for %s", resp.StatusCode, bodyText, truncateEndpoint(sub.Endpoint))
			lastErr = fmt.Sprintf("HTTP %d %s", resp.StatusCode, bodyText)
		} else {
			log.Printf("[push] push service returned HTTP %d for %s", resp.StatusCode, truncateEndpoint(sub.Endpoint))
			lastErr = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		failed++
	}
	return sent, failed, lastErr
}

func eventAllowed(eventType string, cfg store.Settings) bool {
	switch eventType {
	case "download_done":
		return cfg.NotifyDownloadDone
	case "ftp_done":
		return cfg.NotifyFTPDone
	case "install_done":
		return cfg.NotifyInstallDone
	case "error":
		return cfg.NotifyErrors
	case "low_space":
		return cfg.NotifyLowSpace
	case "test":
		return true
	default:
		return true
	}
}

func truncateEndpoint(ep string) string {
	if len(ep) <= 60 {
		return ep
	}
	return ep[:57] + "..."
}
