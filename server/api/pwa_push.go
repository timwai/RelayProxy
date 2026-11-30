package api

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"relayproxy/server/repository"
)

var pwaPushHTTP = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxIdleConns: 8, IdleConnTimeout: 30 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (h *PWAHandler) initPush() error {
	for _, q := range []string{
		"CREATE TABLE IF NOT EXISTS pwa_message_state (device_id TEXT NOT NULL, message_id TEXT NOT NULL, is_read INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(device_id,message_id), FOREIGN KEY(device_id) REFERENCES devices(id) ON DELETE CASCADE, FOREIGN KEY(message_id) REFERENCES messages(id) ON DELETE CASCADE)",
		"CREATE TABLE IF NOT EXISTS pwa_vapid (id INTEGER PRIMARY KEY CHECK(id=1), private_key BLOB NOT NULL)",
		"CREATE TABLE IF NOT EXISTS pwa_subscriptions (device_id TEXT PRIMARY KEY, identity_id TEXT NOT NULL, fingerprint TEXT NOT NULL, endpoint TEXT NOT NULL UNIQUE, FOREIGN KEY(device_id) REFERENCES devices(id) ON DELETE CASCADE)",
		"CREATE TABLE IF NOT EXISTS pwa_subscription_keys (device_id TEXT PRIMARY KEY, endpoint TEXT NOT NULL, p256dh TEXT NOT NULL, auth_secret TEXT NOT NULL, preview INTEGER NOT NULL DEFAULT 1, FOREIGN KEY(device_id) REFERENCES pwa_subscriptions(device_id) ON DELETE CASCADE)",
	} {
		if _, err := h.db.Exec(q); err != nil {
			return err
		}
	}
	var raw []byte
	err := h.db.QueryRow("SELECT private_key FROM pwa_vapid WHERE id=1").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if e != nil {
			return e
		}
		raw, e = x509.MarshalECPrivateKey(key)
		if e != nil {
			return e
		}
		if _, e = h.db.Exec("INSERT OR IGNORE INTO pwa_vapid(id,private_key) VALUES(1,?)", raw); e != nil {
			return e
		}
		err = h.db.QueryRow("SELECT private_key FROM pwa_vapid WHERE id=1").Scan(&raw)
	}
	if err != nil {
		return err
	}
	h.key, err = x509.ParseECPrivateKey(raw)
	return err
}
func (h *PWAHandler) publicKey() string {
	return base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), h.key.X, h.key.Y))
}
func (h *PWAHandler) pushKey(w http.ResponseWriter, r *http.Request, s pwaSession) {
	writeJSON(w, 200, map[string]string{"publicKey": h.publicKey()})
}

// Strict provider allowlist, no redirects or caller-controlled proxy.
func pwaEndpoint(raw string) (*url.URL, error) {
	if len(raw) > 4096 {
		return nil, errors.New("endpoint too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Path == "" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("invalid push endpoint")
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "fcm.googleapis.com", "updates.push.services.mozilla.com", "web.push.apple.com", "push.services.mozilla.com":
		return u, nil
	}
	if strings.HasSuffix(host, ".push.apple.com") || strings.HasSuffix(host, ".notify.windows.com") {
		return u, nil
	}
	return nil, errors.New("unsupported push provider")
}
func (h *PWAHandler) subscribe(w http.ResponseWriter, r *http.Request, s pwaSession) {
	var b struct {
		Endpoint string
		P256DH   string
		Auth     string
		Preview  *bool
	}
	if !pwaDecode(w, r, &b) {
		return
	}
	if _, err := pwaEndpoint(b.Endpoint); err != nil {
		writeError(w, 400, "unsupported push endpoint")
		return
	}
	hasKeys := b.P256DH != "" || b.Auth != ""
	if hasKeys {
		public, err := base64.RawURLEncoding.DecodeString(b.P256DH)
		secret, secretErr := base64.RawURLEncoding.DecodeString(b.Auth)
		if err != nil || secretErr != nil || len(public) != 65 || len(secret) != 16 {
			writeError(w, 400, "invalid push keys")
			return
		}
		if _, err := ecdh.P256().NewPublicKey(public); err != nil {
			writeError(w, 400, "invalid push public key")
			return
		}
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, 500, "subscription unavailable")
		return
	}
	defer tx.Rollback()
	_, err = tx.Exec("INSERT INTO pwa_subscriptions(device_id,identity_id,fingerprint,endpoint) VALUES(?,?,?,?) ON CONFLICT(device_id) DO UPDATE SET identity_id=excluded.identity_id,fingerprint=excluded.fingerprint,endpoint=excluded.endpoint", s.device, s.identity, s.fingerprint, b.Endpoint)
	if err == nil && hasKeys {
		preview := b.Preview == nil || *b.Preview
		_, err = tx.Exec("INSERT INTO pwa_subscription_keys(device_id,endpoint,p256dh,auth_secret,preview) VALUES(?,?,?,?,?) ON CONFLICT(device_id) DO UPDATE SET endpoint=excluded.endpoint,p256dh=excluded.p256dh,auth_secret=excluded.auth_secret,preview=excluded.preview", s.device, b.Endpoint, b.P256DH, b.Auth, preview)
	} else if err == nil {
		// Older clients can still receive generic notifications. Never reuse
		// encryption keys for an endpoint that has changed.
		_, err = tx.Exec("DELETE FROM pwa_subscription_keys WHERE device_id=? AND endpoint<>?", s.device, b.Endpoint)
	}
	if err != nil || tx.Commit() != nil {
		writeError(w, 409, "subscription unavailable")
		return
	}
	w.WriteHeader(204)
}
func (h *PWAHandler) unsubscribe(w http.ResponseWriter, r *http.Request, s pwaSession) {
	if _, err := h.db.Exec("DELETE FROM pwa_subscriptions WHERE device_id=?", s.device); err != nil {
		writeError(w, 500, "unsubscribe failed")
		return
	}
	w.WriteHeader(204)
}
func (h *PWAHandler) notify(message *repository.MessageRecord, device string) (bool, string) {
	identity := message.IdentityID
	var platform, fp string
	if h.db.QueryRow("SELECT platform,public_key_fingerprint FROM devices WHERE id=? AND identity_id=?", device, identity).Scan(&platform, &fp) != nil || platform != "pwa" {
		return false, ""
	}
	s := pwaSession{device: device, identity: identity, fingerprint: fp}
	if !h.allowed(s) {
		return true, "offline"
	}
	var endpoint, public, auth string
	var preview bool
	if h.db.QueryRow(`SELECT sub.endpoint,COALESCE(k.p256dh,''),COALESCE(k.auth_secret,''),COALESCE(k.preview,0)
 FROM pwa_subscriptions sub LEFT JOIN pwa_subscription_keys k ON k.device_id=sub.device_id AND k.endpoint=sub.endpoint
 WHERE sub.device_id=? AND sub.identity_id=? AND sub.fingerprint=?`, device, identity, fp).Scan(&endpoint, &public, &auth, &preview) != nil {
		return true, "offline"
	}
	u, err := pwaEndpoint(endpoint)
	if err != nil {
		return true, "failed"
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return true, "offline"
	}
	// A legacy or privacy-mode subscription receives only a generic notification.
	var payload []byte
	if preview && public != "" && auth != "" {
		payload, err = encryptPWAPush(public, auth, pwaNotificationPayload(message))
		if err != nil {
			return true, "failed"
		}
	}
	claims, _ := json.Marshal(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": time.Now().Add(time.Hour).Unix()})
	enc := base64.RawURLEncoding
	jwt := enc.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(jwt))
	r, sig, err := ecdsa.Sign(rand.Reader, h.key, digest[:])
	if err != nil {
		return true, "failed"
	}
	b := make([]byte, 64)
	r.FillBytes(b[:32])
	sig.FillBytes(b[32:])
	jwt += "." + enc.EncodeToString(b)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(payload))
	if err != nil {
		return true, "failed"
	}
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+h.publicKey())
	if len(payload) > 0 {
		req.Header.Set("Content-Encoding", "aes128gcm")
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	req.Header.Set("TTL", "3600")
	req.Header.Set("Urgency", "normal")
	if !h.allowed(s) {
		return true, "offline"
	}
	resp, err := pwaPushHTTP.Do(req)
	if err != nil {
		return true, "failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 || resp.StatusCode == 410 {
		_, _ = h.db.Exec("DELETE FROM pwa_subscriptions WHERE device_id=? AND endpoint=?", device, endpoint)
		return true, "offline"
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return true, "queued"
	}
	return true, "failed"
}
