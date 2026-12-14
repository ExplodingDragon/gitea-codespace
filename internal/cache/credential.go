// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cache

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type credentialClaims struct {
	CacheID   string `json:"c"`
	Namespace string `json:"n"`
	Expires   int64  `json:"e"`
}

// SignCredential creates a short-lived credential for one cache component.
// The component role determines the permitted repository paths. A mirror
// credential has an empty namespace; a build credential includes its private
// namespace. Each cache has a distinct key, so validation does not require a
// Manager round trip.
func SignCredential(secret []byte, cacheID, namespace string, expires time.Time) (string, error) {
	claims := credentialClaims{CacheID: cacheID, Namespace: namespace, Expires: expires.Unix()}
	if len(secret) < 32 || cacheID == "" || !expires.After(time.Now()) {
		return "", fmt.Errorf("invalid cache credential claims")
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// VerifyCredential checks the token locally. Authorization of the namespace
// is performed by the cache service according to its configured role.
func VerifyCredential(secret []byte, cacheID, token string, now time.Time) (Session, error) {
	payloadText, signatureText, ok := strings.Cut(token, ".")
	if !ok || len(secret) < 32 {
		return Session{}, fmt.Errorf("invalid cache credential")
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadText)
	if err != nil {
		return Session{}, fmt.Errorf("invalid cache credential")
	}
	signature, err := base64.RawURLEncoding.DecodeString(signatureText)
	if err != nil {
		return Session{}, fmt.Errorf("invalid cache credential")
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(payload)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return Session{}, fmt.Errorf("invalid cache credential")
	}
	var claims credentialClaims
	if err := json.Unmarshal(payload, &claims); err != nil || claims.CacheID != cacheID || claims.Expires <= now.Unix() {
		return Session{}, fmt.Errorf("expired or invalid cache credential")
	}
	return Session{Namespace: claims.Namespace, ExpiresAt: time.Unix(claims.Expires, 0)}, nil
}
