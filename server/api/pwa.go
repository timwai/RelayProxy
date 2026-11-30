package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"relayproxy/internal/messageutil"
	"relayproxy/server/repository"
)

const pwaCapability = "pwa.messages"
const pwaCookie = "__Secure-relay_pwa"

//go:embed pwa_static/*
var pwaAssets embed.FS

type pwaChallenge struct{ expires time.Time }
type pwaSession struct {
	device, identity, fingerprint string
	expires                       time.Time
}
type PWAHandler struct {
	db         *repository.DB
	push       *PublicPushHandler
	mux        *http.ServeMux
	mu         sync.Mutex
	challenges map[string]pwaChallenge
	sessions   map[[32]byte]pwaSession
	key        *ecdsa.PrivateKey
	slots      chan struct{}
}

func NewPWAHandler(db *repository.DB, push *PublicPushHandler) (*PWAHandler, error) {
	h := &PWAHandler{db: db, push: push, mux: http.NewServeMux(), challenges: map[string]pwaChallenge{}, sessions: map[[32]byte]pwaSession{}, slots: make(chan struct{}, 8)}
	if err := h.initPush(); err != nil {
		return nil, err
	}
	assets, err := fs.Sub(pwaAssets, "pwa_static")
	if err != nil {
		return nil, err
	}
	h.mux.HandleFunc("GET /pwa", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/pwa/", http.StatusTemporaryRedirect)
	})
	h.mux.HandleFunc("GET /pwa/{asset...}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("asset")
		if name == "" {
			name = "index.html"
		}
		switch name {
		case "index.html", "app.js", "style.css", "manifest.webmanifest", "sw.js", "icon.svg", "icon-192.png", "icon-512.png":
		default:
			http.NotFound(w, r)
			return
		}
		data, e := fs.ReadFile(assets, name)
		if e != nil {
			http.NotFound(w, r)
			return
		}
		types := map[string]string{"index.html": "text/html; charset=utf-8", "app.js": "text/javascript; charset=utf-8", "style.css": "text/css; charset=utf-8", "manifest.webmanifest": "application/manifest+json", "sw.js": "text/javascript; charset=utf-8", "icon.svg": "image/svg+xml", "icon-192.png": "image/png", "icon-512.png": "image/png"}
		w.Header().Set("Content-Type", types[name])
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(data)
	})
	h.mux.HandleFunc("POST /api/v1/pwa/challenge", h.challenge)
	h.mux.HandleFunc("POST /api/v1/pwa/session", h.login)
	h.mux.HandleFunc("GET /api/v1/pwa/messages", h.authorize(h.messages))
	h.mux.HandleFunc("POST /api/v1/pwa/messages/read", h.authorize(h.markRead))
	h.mux.HandleFunc("POST /api/v1/pwa/messages/manage", h.authorize(h.manageMessages))
	h.mux.HandleFunc("DELETE /api/v1/pwa/messages", h.authorize(h.clearMessages))
	h.mux.HandleFunc("GET /api/v1/pwa/devices", h.authorize(h.devices))
	h.mux.HandleFunc("POST /api/v1/pwa/messages", h.authorize(h.send))
	h.mux.HandleFunc("GET /api/v1/pwa/push/key", h.authorize(h.pushKey))
	h.mux.HandleFunc("POST /api/v1/pwa/push/subscription", h.authorize(h.subscribe))
	h.mux.HandleFunc("DELETE /api/v1/pwa/push/subscription", h.authorize(h.unsubscribe))
	h.mux.HandleFunc("POST /api/v1/pwa/logout", h.authorize(h.logout))
	push.pwa = h
	return h, nil
}

// Only explicitly named public paths are served. Admin routes remain private.
func WithPublicPWA(next http.Handler, h *PWAHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect && !r.URL.IsAbs() && (r.URL.Path == "/pwa" || strings.HasPrefix(r.URL.Path, "/pwa/") || strings.HasPrefix(r.URL.Path, "/api/v1/pwa/")) {
			h.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func (h *PWAHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; worker-src 'self'; manifest-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	if r.TLS == nil {
		writeError(w, 426, "HTTPS required")
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" && !validMutationOrigin(r) {
		writeError(w, 403, "invalid origin")
		return
	}
	h.mux.ServeHTTP(w, r)
}
func pwaToken() (string, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b), err
}
func pwaDecode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		writeError(w, 400, "invalid JSON")
		return false
	}
	return true
}
func (h *PWAHandler) challenge(w http.ResponseWriter, r *http.Request) {
	n, err := pwaToken()
	if err != nil {
		writeError(w, 500, "challenge unavailable")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for k, v := range h.challenges {
		if !now.Before(v.expires) {
			delete(h.challenges, k)
		}
	}
	if len(h.challenges) >= 1024 {
		writeError(w, 429, "try again later")
		return
	}
	h.challenges[n] = pwaChallenge{now.Add(45 * time.Second)}
	writeJSON(w, 200, map[string]string{"nonce": n})
}

type pwaLogin struct {
	Identity     string
	Name         string
	Installation string
	PublicKey    string
	Nonce        string
	Signature    string
}

func (h *PWAHandler) login(w http.ResponseWriter, r *http.Request) {
	var b pwaLogin
	if !pwaDecode(w, r, &b) {
		return
	}
	h.mu.Lock()
	c, ok := h.challenges[b.Nonce]
	delete(h.challenges, b.Nonce)
	h.mu.Unlock()
	if !ok || !time.Now().Before(c.expires) {
		writeError(w, 401, "challenge expired")
		return
	}
	if len(b.Identity) != 16 || len(b.Name) == 0 || len(b.Name) > 100 || strings.TrimSpace(b.Name) != b.Name || strings.ContainsAny(b.Name, "\r\n") || len(b.Installation) != 36 || strings.ContainsAny(b.Installation, "\r\n") {
		writeError(w, 400, "invalid identity or device name")
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(b.PublicKey)
	if err != nil || len(raw) > 256 {
		writeError(w, 400, "invalid key")
		return
	}
	parsed, err := x509.ParsePKIXPublicKey(raw)
	key, valid := parsed.(*ecdsa.PublicKey)
	if err != nil || !valid || key.Curve != elliptic.P256() {
		writeError(w, 400, "invalid key")
		return
	}
	sig, err := base64.RawURLEncoding.DecodeString(b.Signature)
	hash := sha256.Sum256([]byte(strings.Join([]string{"relayproxy.pwa.v1", b.Nonce, b.Identity, b.Name, b.Installation, b.PublicKey}, "\n")))
	if err != nil || len(sig) != 64 || !ecdsa.Verify(key, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		writeError(w, 401, "invalid signature")
		return
	}
	access, err := h.db.ResolveIdentity(b.Identity)
	if err != nil {
		writeError(w, 403, "identity unavailable")
		return
	}
	fpHash := sha256.Sum256(raw)
	fingerprint := "pwa:" + hex.EncodeToString(fpHash[:])
	auth, err := h.db.ObserveIdentityDevice(*access, repository.DeviceIdentityObservation{Fingerprint: fingerprint, InstallationID: b.Installation, PublicKey: raw, DeviceName: b.Name, Platform: "pwa", Arch: "web", ClientVersion: "1", RequestedCapabilities: []string{pwaCapability}})
	if err != nil {
		writeError(w, 403, "enrollment unavailable")
		return
	}
	if auth.State != repository.EnrollmentApproved {
		writeJSON(w, 200, map[string]string{"state": auth.State})
		return
	}
	s := pwaSession{auth.DeviceID, access.IdentityID, fingerprint, time.Now().Add(24 * time.Hour)}
	if !h.allowed(s) {
		writeError(w, 403, "message capability not approved")
		return
	}
	token, err := pwaToken()
	if err != nil {
		writeError(w, 500, "session unavailable")
		return
	}
	h.mu.Lock()
	for k, v := range h.sessions {
		if !time.Now().Before(v.expires) || v.device == s.device {
			delete(h.sessions, k)
		}
	}
	if len(h.sessions) >= 4096 {
		h.mu.Unlock()
		writeError(w, 429, "try again later")
		return
	}
	h.sessions[sha256.Sum256([]byte(token))] = s
	h.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: pwaCookie, Value: token, Path: "/api/v1/pwa/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 86400})
	writeJSON(w, 200, map[string]string{"state": "approved", "deviceId": s.device})
}
func (h *PWAHandler) allowed(s pwaSession) bool {
	var count int
	err := h.db.QueryRow(`SELECT COUNT(*) FROM devices d JOIN device_identities di ON di.device_id=d.id JOIN identities i ON i.id=d.identity_id
 WHERE d.id=? AND d.identity_id=? AND di.fingerprint=? AND d.platform='pwa' AND d.approval_state='approved' AND di.status='approved' AND i.status='active'
 AND EXISTS (SELECT 1 FROM json_each(d.approved_capabilities) WHERE value=?)`, s.device, s.identity, s.fingerprint, pwaCapability).Scan(&count)
	return err == nil && count == 1
}
func (h *PWAHandler) authorize(next func(http.ResponseWriter, *http.Request, pwaSession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie(pwaCookie)
		if err != nil {
			writeError(w, 401, "session required")
			return
		}
		h.mu.Lock()
		s, ok := h.sessions[sha256.Sum256([]byte(c.Value))]
		h.mu.Unlock()
		if !ok || !time.Now().Before(s.expires) {
			writeError(w, 401, "session expired")
			return
		}
		if !h.allowed(s) {
			writeError(w, 403, "device not authorized")
			return
		}
		next(w, r, s)
	}
}
func (h *PWAHandler) messages(w http.ResponseWriter, r *http.Request, s pwaSession) {
	// Every row is bound to this exact device, never merely the identity.
	rows, err := h.db.QueryContext(r.Context(), `SELECT m.id,m.title,m.content,COALESCE(m.source,''),COALESCE(m.message_type,''),COALESCE(m.verification_code,''),m.created_at,COALESCE(st.is_read,0)
 FROM messages m JOIN message_deliveries md ON md.message_id=m.id
 LEFT JOIN pwa_message_state st ON st.device_id=md.device_id AND st.message_id=m.id
 WHERE md.device_id=? AND m.identity_id=? AND COALESCE(st.hidden,0)=0 ORDER BY m.created_at DESC,m.id DESC LIMIT 500`, s.device, s.identity)
	if err != nil {
		writeError(w, 500, "message history unavailable")
		return
	}
	defer rows.Close()
	type item struct {
		ID               string    `json:"id"`
		Title            string    `json:"title"`
		Content          string    `json:"content"`
		Source           string    `json:"source"`
		MessageType      string    `json:"messageType"`
		VerificationCode string    `json:"verificationCode"`
		CreatedAt        time.Time `json:"createdAt"`
		Read             bool      `json:"read"`
	}
	list := make([]item, 0)
	for rows.Next() {
		var m item
		if rows.Scan(&m.ID, &m.Title, &m.Content, &m.Source, &m.MessageType, &m.VerificationCode, &m.CreatedAt, &m.Read) != nil {
			writeError(w, 500, "message history unavailable")
			return
		}
		list = append(list, m)
	}
	if rows.Err() != nil {
		writeError(w, 500, "message history unavailable")
		return
	}
	writeJSON(w, 200, list)
}

// Message state is per-device. Never delete a shared Server message.
func (h *PWAHandler) markRead(w http.ResponseWriter, r *http.Request, s pwaSession) {
	var b struct{ ID string }
	if !pwaDecode(w, r, &b) {
		return
	}
	result, err := h.db.ExecContext(r.Context(), `INSERT INTO pwa_message_state(device_id,message_id,is_read,hidden)
 SELECT md.device_id,m.id,1,0 FROM messages m JOIN message_deliveries md ON md.message_id=m.id
 WHERE md.device_id=? AND m.identity_id=? AND m.id=?
 ON CONFLICT(device_id,message_id) DO UPDATE SET is_read=1`, s.device, s.identity, b.ID)
	if err != nil {
		writeError(w, 500, "read state unavailable")
		return
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		writeError(w, 404, "message not found")
		return
	}
	w.WriteHeader(204)
}

// Bulk operations are atomic and scoped to the current authorized inbox.
func (h *PWAHandler) manageMessages(w http.ResponseWriter, r *http.Request, s pwaSession) {
	var b struct {
		Action string
		IDs    []string
		All    bool
	}
	if !pwaDecode(w, r, &b) {
		return
	}
	if (b.Action != "read" && b.Action != "hide") || len(b.IDs) > 500 || (b.All && len(b.IDs) != 0) || (!b.All && len(b.IDs) == 0) || (b.All && b.Action == "hide") {
		writeError(w, 400, "invalid message operation")
		return
	}
	hidden := b.Action == "hide"
	query := `INSERT INTO pwa_message_state(device_id,message_id,is_read,hidden)
 SELECT md.device_id,m.id,1,? FROM messages m JOIN message_deliveries md ON md.message_id=m.id
 WHERE md.device_id=? AND m.identity_id=?`
	args := []any{hidden, s.device, s.identity}
	if !b.All {
		ids, err := json.Marshal(b.IDs)
		if err != nil {
			writeError(w, 400, "invalid message IDs")
			return
		}
		query += " AND m.id IN (SELECT value FROM json_each(?))"
		args = append(args, string(ids))
	}
	query += " ON CONFLICT(device_id,message_id) DO UPDATE SET is_read=1,hidden=MAX(pwa_message_state.hidden,excluded.hidden)"
	if _, err := h.db.ExecContext(r.Context(), query, args...); err != nil {
		writeError(w, 500, "message operation failed")
		return
	}
	w.WriteHeader(204)
}

func (h *PWAHandler) clearMessages(w http.ResponseWriter, r *http.Request, s pwaSession) {
	_, err := h.db.ExecContext(r.Context(), `INSERT INTO pwa_message_state(device_id,message_id,is_read,hidden)
 SELECT md.device_id,m.id,1,1 FROM messages m JOIN message_deliveries md ON md.message_id=m.id
 WHERE md.device_id=? AND m.identity_id=?
 ON CONFLICT(device_id,message_id) DO UPDATE SET is_read=1,hidden=1`, s.device, s.identity)
	if err != nil {
		writeError(w, 500, "clear failed")
		return
	}
	w.WriteHeader(204)
}

func (h *PWAHandler) devices(w http.ResponseWriter, r *http.Request, s pwaSession) {
	targets, err := h.db.ResolveMessageTargetsForIdentity(s.identity, true, nil)
	if err != nil {
		writeError(w, 500, "devices unavailable")
		return
	}
	out := make([]map[string]string, 0, len(targets))
	for _, d := range targets {
		out = append(out, map[string]string{"id": d.ID, "name": d.Name})
	}
	writeJSON(w, 200, out)
}
func (h *PWAHandler) send(w http.ResponseWriter, r *http.Request, s pwaSession) {
	var b struct {
		DeviceID string
		Title    string
		Content  string
	}
	if !pwaDecode(w, r, &b) {
		return
	}
	b.Title = strings.TrimSpace(b.Title)
	b.Content = strings.TrimSpace(b.Content)
	if b.Title == "" {
		b.Title = "RelayProxy 消息"
	}
	if b.Content == "" || len(b.Content) > 12000 || len(b.Title) > 200 || b.DeviceID == "" {
		writeError(w, 400, "invalid message")
		return
	}
	targets, err := h.db.ResolveMessageTargetsForIdentity(s.identity, false, []string{b.DeviceID})
	if err != nil || len(targets) != 1 {
		writeError(w, 403, "target not authorized")
		return
	}
	var name string
	if h.db.QueryRow("SELECT name FROM devices WHERE id=? AND identity_id=?", s.device, s.identity).Scan(&name) != nil {
		writeError(w, 403, "sender unavailable")
		return
	}
	c := messageutil.MatchMessageRules(b.Content, []messageutil.MessageRule{messageutil.DefaultMessageRule()})
	m := &repository.MessageRecord{IdentityID: s.identity, Title: b.Title, Content: b.Content, Source: name, MessageType: c.Type, MessageRule: c.RuleName, VerificationCode: c.VerificationCode, Popup: c.Popup, PopupType: c.Type, CreatedAt: time.Now().UTC()}
	if err := h.db.CreateMessage(m, targets); err != nil {
		writeError(w, 500, "message could not be saved")
		return
	}
	h.push.deliverMessage(m)
	writeJSON(w, 201, map[string]string{"id": m.ID, "status": m.Deliveries[0].Status})
}
func (h *PWAHandler) logout(w http.ResponseWriter, r *http.Request, s pwaSession) {
	if _, err := h.db.Exec("DELETE FROM pwa_subscriptions WHERE device_id=?", s.device); err != nil {
		writeError(w, 500, "logout failed")
		return
	}
	if c, err := r.Cookie(pwaCookie); err == nil {
		h.mu.Lock()
		delete(h.sessions, sha256.Sum256([]byte(c.Value)))
		h.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: pwaCookie, Path: "/api/v1/pwa/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	w.WriteHeader(204)
}
