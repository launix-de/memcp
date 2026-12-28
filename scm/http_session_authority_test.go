/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import (
	"net/http/httptest"
	"testing"
)

func TestHTTPPersistentSessionCredentialScope(t *testing.T) {
	var evictions HTTPSessionEvictions
	defer evictions.Close()
	var current *SessionState
	server := &HttpServer{callback: NewFunc(func(args ...Scmer) Scmer {
		current = Apply(args[0], NewString("__session_state")).Any().(*SessionState)
		return NewNil()
	})}
	request := func(id, user, password, token string) *SessionState {
		t.Helper()
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("X-Session-Id", id)
		if user != "" {
			req.SetBasicAuth(user, password)
		} else if token != "" {
			req.Header.Set("Authorization", token)
		}
		current = nil
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		if response.Code != 200 || current == nil {
			t.Fatalf("session missing, status %d", response.Code)
		}
		return current
	}
	id := t.Name()
	seen := make(map[*SessionState]bool)
	defer func() {
		httpStates.Range(func(key, value any) bool {
			if ss := value.(*SessionState); seen[ss] {
				evictions.Evict(key.(string), ss)
			}
			return true
		})
	}()
	for _, scope := range [][4]string{
		{id, "alice", "first", ""}, {id, "alice", "second", ""}, {id, "bob", "first", ""},
		{id, "", "", ""}, {id, "", "", "Bearer first"}, {id, "", "", "Bearer second"},
		{id + "-other", "alice", "first", ""},
	} {
		ss := request(scope[0], scope[1], scope[2], scope[3])
		if seen[ss] {
			t.Fatal("distinct authentication scopes shared one session")
		}
		seen[ss] = true
		if ss != request(scope[0], scope[1], scope[2], scope[3]) {
			t.Fatal("same credential scope lost its persistent session")
		}
	}
}

func TestHTTPSessionPrincipalBinding(t *testing.T) {
	bind := Globalenv.Vars["bind_session_principal"]
	ss := NewAny(&SessionState{})
	check := func(namespace, id string) {
		t.Helper()
		if got := Apply(bind, ss, NewString(namespace), NewString(id)); !got.IsBool() || !got.Bool() {
			t.Fatal("binding failed")
		}
	}
	check("sql", "account-1")
	for _, other := range [][2]string{{"sql", "account-2"}, {"other", "account-1"}} {
		func() {
			defer func() {
				if recover() != "session authority changed; use a new session identifier" {
					t.Fatal("expected a principal mismatch")
				}
			}()
			check(other[0], other[1])
		}()
		check("sql", "account-1")
	}
}
