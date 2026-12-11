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

// TODO:GOVERSION:1.22: remove this file together with servemux.go after migrating callers to net/http.

package httputil_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"gopkg.in/check.v1"

	"github.com/snapcore/snapd/httputil"
)

type serveMuxSuite struct{}

var _ = check.Suite(&serveMuxSuite{})

func (s *serveMuxSuite) TestRoutes(c *check.C) {
	mux := httputil.NewServeMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		fmt.Fprint(w, "not found")
	}))
	for _, pattern := range []string{"/{$}", "/v2/snaps/{name}", "/v2/snaps/{name}/file", "/v2/confdb/{account}/{schema}/{view}", "/v2/snaps", "/v2/snaps/literal", "/v2/debug/pprof/"} {
		pattern := pattern
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s|%s|%s|%s|%s", pattern, httputil.PathValue(r, "name"), httputil.PathValue(r, "account"), httputil.PathValue(r, "schema"), httputil.PathValue(r, "view"))
		})
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{"/", "/{$}||||", 200},
		{"/unknown", "not found", 404},
		{"/v2/snaps", "/v2/snaps||||", 200},
		{"/v2/snaps/literal", "/v2/snaps/literal||||", 200},
		{"/v2/snaps/foo", "/v2/snaps/{name}|foo|||", 200},
		{"/v2/snaps/foo/file", "/v2/snaps/{name}/file|foo|||", 200},
		{"/v2/snaps/foo/extra", "not found", 404},
		{"/v2/snaps/", "not found", 404},
		{"/v2/snaps/foo/", "not found", 404},
		{"/v2/snaps/a%20b?name=ignored", "/v2/snaps/{name}|a b|||", 200},
		{"/v2/snaps/a%2Fb", "not found", 404},
		{"/v2/snaps/a%252Fb", "/v2/snaps/{name}|a%2Fb|||", 200},
		{"/v2/confdb/system/network/admin", "/v2/confdb/{account}/{schema}/{view}||system|network|admin", 200},
		{"/v2/debug/pprof/heap", "/v2/debug/pprof/||||", 200},
		{"/v2/debug/pprofx/heap", "not found", 404},
	} {
		for _, method := range []string{"GET", "POST", "HEAD"} {
			req := httptest.NewRequest(method, tc.path, nil)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			c.Check(rec.Code, check.Equals, tc.status, check.Commentf("%s %s", method, tc.path))
			c.Check(rec.Body.String(), check.Equals, tc.body, check.Commentf("%s %s", method, tc.path))
		}
	}
}

func (s *serveMuxSuite) TestHandler(c *check.C) {
	mux := httputil.NewServeMux(http.NotFoundHandler())
	handler := &http.ServeMux{}
	mux.Handle("/v2/snaps/{name}", handler)
	req := httptest.NewRequest("GET", "/v2/snaps/foo", nil)
	got, pattern := mux.Handler(req)
	c.Check(got, check.Equals, handler)
	c.Check(pattern, check.Equals, "/v2/snaps/{name}")
	c.Check(httputil.PathValue(req, "name"), check.Equals, "foo")
}

func (s *serveMuxSuite) TestInvalidPatterns(c *check.C) {
	mux := httputil.NewServeMux(http.NotFoundHandler())
	handler := http.NotFoundHandler()
	for _, pattern := range []string{"/v2/{invalid-name}", "/v2/{name...}", "/v2/{name}/prefix{suffix}"} {
		c.Check(func() { mux.Handle(pattern, handler) }, check.PanicMatches, "invalid wildcard in pattern .*", check.Commentf("pattern %q", pattern))
	}
	mux.Handle("/v2/{name}", handler)
	c.Check(func() { mux.Handle("/v2/{name}", handler) }, check.PanicMatches, "duplicate pattern .*")
}

func (s *serveMuxSuite) TestRedirects(c *check.C) {
	mux := httputil.NewServeMux(http.NotFoundHandler())
	mux.HandleFunc("/v2/debug/pprof/", func(http.ResponseWriter, *http.Request) { c.Fatal("unexpected handler call") })
	for _, tc := range []struct{ path, location string }{
		{"/v2/debug/pprof", "/v2/debug/pprof/"},
		{"/v2//snaps/foo", "/v2/snaps/foo"},
		{"/v2/snaps/../changes", "/v2/changes"},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		c.Check(rec.Code, check.Equals, 301)
		c.Check(rec.Header().Get("Location"), check.Equals, tc.location)
		// Handler must return the redirect too, rather than bypass path cleaning.
		handler, _ := mux.Handler(req)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		c.Check(rec.Code, check.Equals, 301)
	}
}

func (s *serveMuxSuite) TestSetPathValue(c *check.C) {
	type key struct{}
	req := httptest.NewRequest("GET", "/", nil).WithContext(context.WithValue(context.Background(), key{}, "kept"))
	c.Check(httputil.PathValue(req, "missing"), check.Equals, "")
	httputil.SetPathValue(req, "name", "foo")
	copy := req.Clone(req.Context())
	httputil.SetPathValue(copy, "name", "bar")
	httputil.SetPathValue(copy, "id", "1")
	c.Check(httputil.PathValue(req, "name"), check.Equals, "foo")
	c.Check(httputil.PathValue(req, "id"), check.Equals, "")
	c.Check(httputil.PathValue(copy, "name"), check.Equals, "bar")
	c.Check(httputil.PathValue(copy, "id"), check.Equals, "1")
	c.Check(copy.Context().Value(key{}), check.Equals, "kept")
}
