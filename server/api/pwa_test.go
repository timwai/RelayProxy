package api

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relayproxy/server/repository"
)

func TestPWAEnrollmentAndMessageIsolation(t *testing.T) {
	router, cleanup := setupTestRouter(t)
	defer cleanup()
	identity := messageTestIdentity(t, router)
	admin, err := router.db.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	other := createMessageDeviceForIdentity(t, router, identity.ID, "pwa-other")
	public := NewPublicPushHandler(router.sessions, router.db)
	h, err := NewPWAHandler(router.db, public)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "https://relay.example"+path, bytes.NewReader(raw))
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("GET", "/api/v1/pwa/messages", nil, nil); rec.Code != 401 {
		t.Fatalf("unauthenticated history: %d", rec.Code)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	login := pwaLogin{Identity: identity.ShortID, Name: "PWA test", Installation: "11111111-2222-4333-8444-555555555555", PublicKey: base64.RawURLEncoding.EncodeToString(spki)}
	sign := func() {
		t.Helper()
		rec := call("POST", "/api/v1/pwa/challenge", struct{}{}, nil)
		var c map[string]string
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &c) != nil {
			t.Fatalf("challenge: %d %s", rec.Code, rec.Body.String())
		}
		login.Nonce = c["nonce"]
		hash := sha256.Sum256([]byte(strings.Join([]string{"relayproxy.pwa.v1", login.Nonce, login.Identity, login.Name, login.Installation, login.PublicKey}, "\n")))
		r, s, err := ecdsa.Sign(rand.Reader, key, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		sig := make([]byte, 64)
		r.FillBytes(sig[:32])
		s.FillBytes(sig[32:])
		login.Signature = base64.RawURLEncoding.EncodeToString(sig)
	}
	sign()
	if rec := call("POST", "/api/v1/pwa/session", login, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "pending") || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("pending enrollment: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("POST", "/api/v1/pwa/session", login, nil); rec.Code != 401 {
		t.Fatalf("challenge replay: %d", rec.Code)
	}
	pending, err := router.db.ListEnrollmentRequestsForIdentity("pending", identity.ID)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending requests: %v %v", pending, err)
	}
	device, err := router.db.ApproveEnrollment(pending[0].ID, admin.ID, []string{pwaCapability})
	if err != nil {
		t.Fatal(err)
	}
	sign()
	rec := call("POST", "/api/v1/pwa/session", login, nil)
	if rec.Code != 200 || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("approved session: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unsafe cookie: %+v", cookie)
	}
	own := &repository.MessageRecord{IdentityID: identity.ID, Title: "own", Content: "验证码 482931", VerificationCode: "482931"}
	unrelated := &repository.MessageRecord{IdentityID: identity.ID, Title: "private-to-other", Content: "hidden"}
	for _, pair := range []struct {
		message *repository.MessageRecord
		target  *repository.Device
	}{{own, device}, {unrelated, other}} {
		if err := router.db.CreateMessage(pair.message, []*repository.Device{pair.target}); err != nil {
			t.Fatal(err)
		}
	}
	rec = call("GET", "/api/v1/pwa/messages", nil, cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "482931") || strings.Contains(rec.Body.String(), "private-to-other") {
		t.Fatalf("message isolation: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("POST", "/api/v1/pwa/messages/read", map[string]string{"id": unrelated.ID}, cookie); rec.Code != 404 {
		t.Fatalf("read unrelated message: %d", rec.Code)
	}
	if rec := call("POST", "/api/v1/pwa/messages/read", map[string]string{"id": own.ID}, cookie); rec.Code != 204 {
		t.Fatalf("read own message: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call("POST", "/api/v1/pwa/messages/manage", map[string]any{"action": "hide", "ids": []string{own.ID, unrelated.ID}}, cookie); rec.Code != 204 {
		t.Fatalf("hide selected: %d %s", rec.Code, rec.Body.String())
	}
	var foreignState int
	if err := router.db.QueryRow("SELECT COUNT(*) FROM pwa_message_state WHERE message_id=?", unrelated.ID).Scan(&foreignState); err != nil || foreignState != 0 {
		t.Fatalf("bulk operation touched foreign message: %d %v", foreignState, err)
	}
	fresh := &repository.MessageRecord{IdentityID: identity.ID, Title: "fresh", Content: "unread"}
	if err := router.db.CreateMessage(fresh, []*repository.Device{device}); err != nil {
		t.Fatal(err)
	}
	if rec := call("POST", "/api/v1/pwa/messages/manage", map[string]any{"action": "read", "all": true}, cookie); rec.Code != 204 {
		t.Fatalf("mark all: %d %s", rec.Code, rec.Body.String())
	}
	var isRead, hidden bool
	if err := router.db.QueryRow("SELECT is_read,hidden FROM pwa_message_state WHERE device_id=? AND message_id=?", device.ID, fresh.ID).Scan(&isRead, &hidden); err != nil || !isRead || hidden {
		t.Fatalf("mark all did not mark visible message read: %v %v %v", isRead, hidden, err)
	}
	if err := router.db.QueryRow("SELECT is_read,hidden FROM pwa_message_state WHERE device_id=? AND message_id=?", device.ID, own.ID).Scan(&isRead, &hidden); err != nil || !hidden {
		t.Fatalf("mark all resurrected hidden message: %v %v", hidden, err)
	}
	if rec := call("DELETE", "/api/v1/pwa/messages", nil, cookie); rec.Code != 204 {
		t.Fatalf("clear: %d %s", rec.Code, rec.Body.String())
	}
	rec = call("GET", "/api/v1/pwa/messages", nil, cookie)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "482931") {
		t.Fatalf("clear inbox: %d %s", rec.Code, rec.Body.String())
	}
	// The existing channel endpoint must route to a PWA without a native tunnel.
	channel := &repository.MessageChannel{ID: "pwa-test", IdentityID: identity.ID, Name: "PWA Test", DeviceIDs: []string{device.ID}}
	if err := router.db.CreateMessageChannel(channel); err != nil {
		t.Fatal(err)
	}
	pushRec := httptest.NewRecorder()
	public.ServeHTTP(pushRec, httptest.NewRequest("GET", "https://relay.example/api/v1/push/pwa-test?message=channel-message", nil))
	if pushRec.Code != 200 {
		t.Fatalf("channel push: %d %s", pushRec.Code, pushRec.Body.String())
	}
	rec = call("GET", "/api/v1/pwa/messages", nil, cookie)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "channel-message") {
		t.Fatalf("channel history: %d %s", rec.Code, rec.Body.String())
	}
	var count int
	if err := router.db.QueryRow("SELECT COUNT(*) FROM messages WHERE id=?", own.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("clear deleted server message: %d %v", count, err)
	}
	if err := router.db.RevokeDevice(device.ID, admin.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if rec := call("GET", "/api/v1/pwa/messages", nil, cookie); rec.Code != 403 {
		t.Fatalf("revoked device: %d", rec.Code)
	}
}

func TestPWAEndpointAllowlist(t *testing.T) {
	for _, endpoint := range []string{"http://fcm.googleapis.com/send/a", "https://127.0.0.1/send", "https://fcm.googleapis.com.evil.test/send", "https://fcm.googleapis.com:8443/send", "https://user@fcm.googleapis.com/send"} {
		if _, err := pwaEndpoint(endpoint); err == nil {
			t.Fatalf("accepted unsafe endpoint: %s", endpoint)
		}
	}
	if _, err := pwaEndpoint("https://fcm.googleapis.com/send/test"); err != nil {
		t.Fatal(err)
	}
}

func TestPWARequiresTLSAndPersistsVAPID(t *testing.T) {
	router, cleanup := setupTestRouter(t)
	defer cleanup()
	public := NewPublicPushHandler(router.sessions, router.db)
	first, err := NewPWAHandler(router.db, public)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewPWAHandler(router.db, public)
	if err != nil || first.publicKey() != second.publicKey() {
		t.Fatalf("VAPID key did not persist: %v", err)
	}
	plain := httptest.NewRecorder()
	second.ServeHTTP(plain, httptest.NewRequest("GET", "/pwa/", nil))
	if plain.Code != 426 {
		t.Fatalf("plaintext PWA: %d", plain.Code)
	}
	secure := httptest.NewRecorder()
	second.ServeHTTP(secure, httptest.NewRequest("GET", "https://relay.example/pwa/", nil))
	if secure.Code != 200 || !strings.Contains(secure.Body.String(), "manifest.webmanifest") {
		t.Fatalf("PWA entry: %d %s", secure.Code, secure.Body.String())
	}
}
