// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2025-2026 Canonical Ltd
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License version 3 as
 * published by the Free Software Foundation.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 *
 */

package store_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/store"
	. "gopkg.in/check.v1"
)

func makeSerial(c *C) *asserts.Serial {
	devKey, _ := assertstest.GenerateKey(752)
	encDevKey, err := asserts.EncodePublicKey(devKey.PublicKey())
	c.Assert(err, IsNil)

	return assertstest.FakeAssertion(map[string]any{
		"type":                "serial",
		"authority-id":        "can0nical",
		"brand-id":            "can0nical",
		"model":               "generic-classic",
		"serial":              "serial-serial",
		"device-key":          string(encDevKey),
		"device-key-sha3-384": devKey.PublicKey().ID(),
	}).(*asserts.Serial)
}

func makeConfdbControl() *asserts.ConfdbControl {
	return assertstest.FakeAssertion(map[string]any{
		"type":     "confdb-control",
		"brand-id": "can0nical",
		"model":    "generic-classic",
		"serial":   "serial-serial",
		"groups":   []any{},
	}).(*asserts.ConfdbControl)
}

type storeMessagingSuite struct {
	baseStoreSuite
}

var _ = Suite(&storeMessagingSuite{})

func (s *storeMessagingSuite) SetUpTest(c *C) {
	s.baseStoreSuite.SetUpTest(c)
}

func (s *storeMessagingSuite) TestExchangeMessagesOK(c *C) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.Check(r.Method, Equals, "POST")
		c.Check(r.URL.Path, Equals, "/v2/messages")
		c.Check(r.Header.Get("Content-Type"), Equals, "application/json")
		c.Check(r.Header.Get("Snap-Device-Authorization"), Equals, `Macaroon root="device-macaroon"`)
		c.Check(r.Header.Get("X-Device-Authorization"), Equals, "")

		body, err := io.ReadAll(r.Body)
		c.Assert(err, IsNil)

		var req store.MessageExchangeRequest
		err = json.Unmarshal(body, &req)
		c.Assert(err, IsNil)
		c.Check(req.Limit, Equals, 10)
		c.Check(req.After, Equals, "token-42")
		c.Check(req.Messages, HasLen, 1)
		c.Check(req.Messages[0].Data, Equals, "response-message-42")

		resp := map[string]any{
			"messages": []map[string]string{
				{
					"format": "assertion",
					"data":   "request-message-43",
					"token":  "token-43",
				},
			},
			"has-pending-messages": true,
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		json.NewEncoder(w).Encode(resp)
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	req := &store.MessageExchangeRequest{
		After: "token-42",
		Limit: 10,
		Messages: []store.Message{
			{Format: "assertion", Data: "response-message-42"},
		},
	}
	resp, err := sto.ExchangeMessages(s.ctx, req)
	c.Assert(err, IsNil)
	c.Assert(resp, NotNil)
	c.Assert(resp.Messages, HasLen, 1)
	c.Check(resp.Messages[0].Data, Equals, "request-message-43")
	c.Check(resp.Messages[0].Token, Equals, "token-43")
	c.Check(resp.HasPendingMessages, Equals, true)
}

func (s *storeMessagingSuite) TestExchangeMessagesNilRequest(c *C) {
	mockServerURL, _ := url.Parse("http://store.example.com")
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	resp, err := sto.ExchangeMessages(s.ctx, nil)
	c.Assert(err, ErrorMatches, "message request cannot be nil")
	c.Check(resp, IsNil)
}

func (s *storeMessagingSuite) TestExchangeMessagesNegativeLimit(c *C) {
	mockServerURL, _ := url.Parse("http://store.example.com")
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	req := &store.MessageExchangeRequest{Limit: -5}

	resp, err := sto.ExchangeMessages(s.ctx, req)
	c.Assert(err, ErrorMatches, "limit must be non-negative, got -5")
	c.Check(resp, IsNil)
}

func (s *storeMessagingSuite) TestExchangeMessagesBadRequest(c *C) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errResp := map[string]any{
			"error-list": []map[string]string{
				{
					"code":    "bad-request",
					"message": "invalid request format",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(errResp)
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	req := &store.MessageExchangeRequest{After: "token-42", Limit: 0}

	resp, err := sto.ExchangeMessages(s.ctx, req)
	c.Assert(
		err,
		ErrorMatches,
		`cannot exchange messages: invalid request format \(code: bad-request\) \(status: 400\)`,
	)
	c.Check(resp, IsNil)
}

func (s *storeMessagingSuite) TestExchangeMessagesServerError(c *C) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte("{}"))
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	req := &store.MessageExchangeRequest{Limit: 10}

	resp, err := sto.ExchangeMessages(s.ctx, req)
	c.Assert(err, ErrorMatches, "cannot exchange messages: got unexpected HTTP status code 500 via POST to .*")
	c.Check(resp, IsNil)
}

func (s *storeMessagingSuite) TestUploadConfdbControlOK(c *C) {
	cc := makeConfdbControl()
	serial := makeSerial(c)

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.Check(r.Method, Equals, "POST")
		c.Check(r.URL.Path, Equals, "/v2/messages/confdb-control")
		c.Check(r.Header.Get("Content-Type"), Equals, "application/json")
		c.Check(r.Header.Get("Snap-Device-Authorization"), Equals, `Macaroon root="device-macaroon"`)
		c.Check(r.Header.Get("X-Device-Authorization"), Equals, "")

		body, err := io.ReadAll(r.Body)
		c.Assert(err, IsNil)

		var req map[string]string
		err = json.Unmarshal(body, &req)
		c.Assert(err, IsNil)
		c.Check(req, DeepEquals, map[string]string{
			"confdb-control": string(asserts.Encode(cc)),
			"serial":         string(asserts.Encode(serial)),
		})

		w.WriteHeader(200)
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	err := sto.UploadConfdbControl(s.ctx, cc, serial)
	c.Assert(err, IsNil)
}

func (s *storeMessagingSuite) TestUploadConfdbControlNilArguments(c *C) {
	mockServerURL, _ := url.Parse("http://store.example.com")
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	for _, t := range []struct {
		cc     *asserts.ConfdbControl
		serial *asserts.Serial
		err    string
	}{
		{nil, makeSerial(c), "confdb-control assertion cannot be nil"},
		{makeConfdbControl(), nil, "serial assertion cannot be nil"},
	} {
		err := sto.UploadConfdbControl(s.ctx, t.cc, t.serial)
		c.Check(err, ErrorMatches, t.err)
	}
}

func (s *storeMessagingSuite) TestUploadConfdbControlEndpointDisabled(c *C) {
	cc := makeConfdbControl()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errResp := map[string]any{
			"error-list": []map[string]string{
				{
					"code":    "endpoint-disabled",
					"message": "messaging is not enabled",
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		json.NewEncoder(w).Encode(errResp)
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	err := sto.UploadConfdbControl(s.ctx, cc, makeSerial(c))
	c.Assert(
		err,
		ErrorMatches,
		`cannot upload confdb-control assertion: messaging is not enabled \(code: endpoint-disabled\) \(status: 404\)`,
	)
}

func (s *storeMessagingSuite) TestUploadConfdbControlServerError(c *C) {
	cc := makeConfdbControl()

	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte("{}"))
	}))
	defer mockServer.Close()

	mockServerURL, _ := url.Parse(mockServer.URL)
	dauthCtx := &testDauthContext{c: c, device: s.device}
	sto := store.New(&store.Config{
		StoreBaseURL: mockServerURL,
	}, dauthCtx)

	err := sto.UploadConfdbControl(s.ctx, cc, makeSerial(c))
	c.Assert(err, ErrorMatches, "cannot upload confdb-control assertion: got unexpected HTTP status code 500 via POST to .*")
}
