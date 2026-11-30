package api

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"relayproxy/server/repository"
)

func TestPWAEncryptionRFC8291(t *testing.T) {
	decode := func(s string) []byte {
		t.Helper()
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sender, err := ecdh.P256().NewPrivateKey(decode("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	ua := decode("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	auth := decode("BTBZMqHH6r4Tts7J_aSIgg")
	salt := decode("DGv6ra1nlYgDCS1FRnbzlw")
	got, err := sealPWAPush(ua, auth, []byte("When I grow up, I want to be a watermelon"), salt, sender)
	if err != nil {
		t.Fatal(err)
	}
	want := decode("DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN")
	if !bytes.Equal(got, want) {
		t.Fatalf("RFC 8291 ciphertext mismatch: %s", base64.RawURLEncoding.EncodeToString(got))
	}
}

func TestPWANotificationPayload(t *testing.T) {
	m := &repository.MessageRecord{ID: "msg_test", Title: "登录验证码", Content: "验证码 628391"}
	var got pwaNotification
	if err := json.Unmarshal(pwaNotificationPayload(m), &got); err != nil || got.Title != m.Title || got.Body != m.Content || got.ID != m.ID {
		t.Fatalf("wrong notification: %+v %v", got, err)
	}
	m.Content = strings.Repeat("中文<&\n", 2000)
	data := pwaNotificationPayload(m)
	if len(data) > pwaMaxPlaintext || !utf8.Valid(data) {
		t.Fatalf("invalid payload length: %d", len(data))
	}
	if err := json.Unmarshal(data, &got); err != nil || !strings.HasSuffix(got.Body, "…") {
		t.Fatalf("truncation failed: %v", err)
	}
}
