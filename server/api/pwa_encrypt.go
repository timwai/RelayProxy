package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"

	"relayproxy/server/repository"
)

// RFC 8291 permits one aes128gcm record of at most 4096 bytes on the wire.
const pwaMaxPlaintext = 3993

type pwaNotification struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

func pwaNotificationPayload(message *repository.MessageRecord) []byte {
	m := pwaNotification{ID: message.ID, Title: message.Title, Body: message.Content}
	if m.Title == "" {
		m.Title = "RelayProxy"
	}
	data, _ := json.Marshal(m)
	if len(data) <= pwaMaxPlaintext {
		return data
	}
	// JSON escaping can expand text. Truncate only at a rune boundary and
	// measure the actual encoded JSON rather than assuming character sizes.
	runes := []rune(m.Body)
	low, high := 0, len(runes)
	var best []byte
	for low <= high {
		mid := low + (high-low)/2
		candidate, _ := json.Marshal(pwaNotification{ID: m.ID, Title: m.Title, Body: string(runes[:mid]) + "…"})
		if len(candidate) <= pwaMaxPlaintext {
			best = candidate
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best != nil {
		return best
	}
	data, _ = json.Marshal(pwaNotification{ID: m.ID, Title: "RelayProxy", Body: "收到一条新消息，打开应用查看。"})
	return data
}

func pwaHMAC(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

func encryptPWAPush(public, auth string, plaintext []byte) ([]byte, error) {
	ua, err := base64.RawURLEncoding.DecodeString(public)
	if err != nil {
		return nil, err
	}
	secret, err := base64.RawURLEncoding.DecodeString(auth)
	if err != nil {
		return nil, err
	}
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return sealPWAPush(ua, secret, plaintext, salt, sender)
}

// Separate deterministic core permits validation against the RFC 8291 example.
func sealPWAPush(ua, auth, plaintext, salt []byte, sender *ecdh.PrivateKey) ([]byte, error) {
	if len(ua) != 65 || len(auth) != 16 || len(salt) != 16 || len(plaintext) > pwaMaxPlaintext {
		return nil, errors.New("invalid web push encryption input")
	}
	receiver, err := ecdh.P256().NewPublicKey(ua)
	if err != nil {
		return nil, err
	}
	shared, err := sender.ECDH(receiver)
	if err != nil {
		return nil, err
	}
	as := sender.PublicKey().Bytes()
	info := append([]byte("WebPush: info\x00"), ua...)
	info = append(info, as...)
	ikm := pwaHMAC(pwaHMAC(auth, shared), append(info, 1))
	prk := pwaHMAC(salt, ikm)
	cek := pwaHMAC(prk, []byte("Content-Encoding: aes128gcm\x00\x01"))[:16]
	nonce := pwaHMAC(prk, []byte("Content-Encoding: nonce\x00\x01"))[:12]
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 21, 86+len(plaintext)+17)
	copy(out, salt)
	binary.BigEndian.PutUint32(out[16:20], 4096)
	out[20] = byte(len(as))
	out = append(out, as...)
	record := append(append([]byte(nil), plaintext...), 2)
	return gcm.Seal(out, nonce, record, nil), nil
}
