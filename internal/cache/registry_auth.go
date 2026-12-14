// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cache

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"time"

	configpkg "gitea.dev/codespace/internal/config"
	"github.com/distribution/reference"
)

// Username is the fixed registry username paired with Manager-issued cache credentials.
const Username = "gitea-codespace"

const (
	authenticationTTL               = 30 * time.Second
	cacheAuthenticationCapacity     = 1024
	registryAuthenticationChallenge = `Basic realm="gitea-codespace-cache"`
)

type sessionEntry struct {
	Session
	expires time.Time
}

func (c *registryCache) verifyToken(value string) (Session, error) {
	if len(value) < 26 || len(value) > 512 || len(c.tokenKey) < 32 {
		return Session{}, errors.New("cache registry session is invalid")
	}
	key := sha256.Sum256([]byte(value))
	now := time.Now()
	c.sessionsMu.Lock()
	cached, found := c.sessions[key]
	c.sessionsMu.Unlock()
	if found && now.Before(cached.expires) {
		return cached.Session, nil
	}
	session, err := VerifyCredential(c.tokenKey, c.id, value, now)
	if err != nil {
		return Session{}, errors.New("cache registry session is invalid")
	}
	if (c.role == configpkg.RoleBuildCache && session.Namespace == "") ||
		(c.role == configpkg.RoleImageMirror && session.Namespace != "") {
		return Session{}, errors.New("cache registry session is invalid")
	}
	c.sessionsMu.Lock()
	defer c.sessionsMu.Unlock()
	if c.sessions == nil {
		c.sessions = make(map[[sha256.Size]byte]sessionEntry)
	}
	for key, entry := range c.sessions {
		if !now.Before(entry.expires) {
			delete(c.sessions, key)
		}
	}
	if len(c.sessions) >= cacheAuthenticationCapacity {
		for key := range c.sessions {
			delete(c.sessions, key)
			break
		}
	}
	expires := now.Add(authenticationTTL)
	if session.ExpiresAt.Before(expires) {
		expires = session.ExpiresAt
	}
	c.sessions[key] = sessionEntry{Session: session, expires: expires}
	return session, nil
}

func registryRequestScope(request *http.Request) (repository, action string) {
	pathValue := request.URL.EscapedPath()
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		if pathValue == "/v2" || pathValue == "/v2/" {
			return "", "ping"
		}
		action = "pull"
	case http.MethodPost, http.MethodPatch, http.MethodPut:
		action = "push"
	default:
		return "", ""
	}
	name, ok := strings.CutPrefix(pathValue, "/v2/")
	if !ok {
		return "", ""
	}
	// Repository segments may themselves be named manifests, blobs or tags.
	end := max(strings.LastIndex(name, "/manifests/"), strings.LastIndex(name, "/blobs/"), strings.LastIndex(name, "/tags/"))
	if end <= 0 {
		return "", ""
	}
	return name[:end], action
}

func (c *registryCache) authorize(request *http.Request, repository, action string) error {
	username, password, ok := request.BasicAuth()
	if !ok {
		return errors.New("cache registry credentials are required")
	}
	if username != Username {
		return errors.New("cache registry credentials are invalid")
	}
	session, err := c.verifyToken(password)
	if err != nil {
		return err
	}
	if action == "ping" {
		return nil
	}
	if c.role == configpkg.RoleImageMirror {
		if action != "pull" {
			return errors.New("cache registry mirror action is not allowed")
		}
		mirror, ok := strings.CutPrefix(repository, "mirror/")
		upstreamID, imagePath, _ := strings.Cut(mirror, "/")
		if !ok || !c.upstreamAllows(upstreamID, imagePath) {
			return errors.New("cache registry mirror repository is not allowed")
		}
		return nil
	}
	prefix := "cache/" + session.Namespace + "/"
	if c.role != configpkg.RoleBuildCache || !strings.HasPrefix(repository, prefix) {
		return errors.New("cache registry repository is not allowed")
	}
	if _, err := reference.WithName(repository); err != nil {
		return errors.New("cache registry repository is invalid")
	}
	// A cross-repository mount also needs access to its source repository.
	values := request.URL.Query()
	mount, from := strings.TrimSpace(values.Get("mount")), values.Get("from")
	if mount == "" && from == "" {
		return nil
	}
	if request.Method != http.MethodPost || mount == "" || from == "" {
		return errors.New("cache registry blob mount is invalid")
	}
	if _, err := reference.WithName(from); err != nil || !strings.HasPrefix(from, prefix) {
		return errors.New("cache registry blob mount source is not allowed")
	}
	return nil
}

func (c *registryCache) upstreamAllows(upstreamID, imagePath string) bool {
	upstream, ok := c.upstreams[upstreamID]
	if !ok {
		return false
	}
	if _, err := reference.WithName(imagePath); err != nil {
		return false
	}
	for _, pattern := range upstream.allow {
		if prefix, wildcard := strings.CutSuffix(pattern, "*"); wildcard {
			if strings.HasPrefix(imagePath, prefix) {
				return true
			}
			continue
		}
		if imagePath == pattern {
			return true
		}
	}
	return false
}
