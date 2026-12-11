// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2026 Canonical Ltd
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License version 3 as
 * published by the Free Software Foundation.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program. If not, see <http://www.gnu.org/licenses/>.
 */

// TODO:GOVERSION:1.22: remove this file and servemux_test.go entirely after migrating callers to net/http.

package httputil

import (
	"context"
	"go/token"
	"net/http"
	"strings"
)

// ServeMux adds whole-segment {name} wildcards and the exact-root pattern
// /{$} to the pre-Go 1.22 http.ServeMux. Literal and subtree routes are handled
// by http.ServeMux; wildcard routes are tried in registration order by its
// fallback handler. Literal/subtree routes must not shadow wildcard routes.
// Unlike Go 1.22, matching uses the decoded URL.Path, preserving the previous
// gorilla/mux behavior (in particular, an escaped slash separates segments).
type ServeMux struct {
	*http.ServeMux
	routes   []serveMuxRoute
	fallback *serveMuxFallback
	notFound http.Handler
}

type serveMuxRoute struct {
	pattern  string
	segments []string
	handler  http.Handler
}

type serveMuxFallback struct{ mux *ServeMux }

// NewServeMux creates a compatibility mux with the given not-found handler.
func NewServeMux(notFound http.Handler) *ServeMux {
	m := &ServeMux{ServeMux: http.NewServeMux(), notFound: notFound}
	m.fallback = &serveMuxFallback{mux: m}
	m.ServeMux.Handle("/", m.fallback)
	return m
}

// Handle registers a literal path, subtree, whole-segment wildcard pattern,
// or /{$}. Methods remain the responsibility of the handler.
func (m *ServeMux) Handle(pattern string, handler http.Handler) {
	if !strings.Contains(pattern, "{") {
		m.ServeMux.Handle(pattern, handler)
		return
	}
	path := pattern
	if pattern == "/{$}" {
		path = "/"
	}
	segments := strings.Split(path, "/")
	for _, segment := range segments {
		if strings.ContainsAny(segment, "{}") {
			if !strings.HasPrefix(segment, "{") || !strings.HasSuffix(segment, "}") || !token.IsIdentifier(segment[1:len(segment)-1]) {
				panic("invalid wildcard in pattern " + pattern)
			}
		}
	}
	for _, route := range m.routes {
		if route.pattern == pattern {
			panic("duplicate pattern " + pattern)
		}
	}
	m.routes = append(m.routes, serveMuxRoute{pattern, segments, handler})
}

// HandleFunc registers a handler function; see Handle.
func (m *ServeMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.Handle(pattern, http.HandlerFunc(handler))
}

// Handler returns the selected handler and pattern and populates path values.
func (m *ServeMux) Handler(r *http.Request) (http.Handler, string) {
	handler, pattern := m.ServeMux.Handler(r)
	if handler == m.fallback {
		return m.match(r)
	}
	return handler, pattern
}

func (m *ServeMux) match(r *http.Request) (http.Handler, string) {
	segments := strings.Split(r.URL.Path, "/")
	for _, route := range m.routes {
		if len(segments) != len(route.segments) {
			continue
		}
		values := make(map[string]string)
		matched := true
		for i, segment := range route.segments {
			if strings.HasPrefix(segment, "{") {
				if segments[i] == "" {
					matched = false
					break
				}
				values[segment[1:len(segment)-1]] = segments[i]
			} else if segment != segments[i] {
				matched = false
				break
			}
		}
		if matched {
			*r = *r.WithContext(context.WithValue(r.Context(), pathValuesKey{}, values))
			return route.handler, route.pattern
		}
	}
	return m.notFound, ""
}

func (f *serveMuxFallback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	handler, _ := f.mux.match(r)
	handler.ServeHTTP(w, r)
}

type pathValuesKey struct{}

// PathValue returns a wildcard value populated by ServeMux or SetPathValue.
func PathValue(r *http.Request, name string) string {
	values, _ := r.Context().Value(pathValuesKey{}).(map[string]string)
	return values[name]
}

// SetPathValue sets a wildcard value on this request without modifying copies.
func SetPathValue(r *http.Request, name, value string) {
	old, _ := r.Context().Value(pathValuesKey{}).(map[string]string)
	values := make(map[string]string, len(old)+1)
	for k, v := range old {
		values[k] = v
	}
	values[name] = value
	*r = *r.WithContext(context.WithValue(r.Context(), pathValuesKey{}, values))
}
