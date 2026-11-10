// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2024 Canonical Ltd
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

package daemon_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/daemon"
	"github.com/snapcore/snapd/overlord/fdestate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/snap/naming"
)

var _ = Suite(&systemSecurebootSuite{})

type systemSecurebootSuite struct {
	apiBaseSuite
}

func (s *systemSecurebootSuite) SetUpTest(c *C) {
	s.apiBaseSuite.SetUpTest(c)

	s.expectRootAccess()
	s.expectWriteAccess(daemon.InterfaceProviderRootAccess{
		Interfaces: []naming.Interface{"fwupd"},
	})

	s.AddCleanup(daemon.MockFdestateEFISecurebootDBUpdatePrepare(func(st *state.State, db fdestate.EFISecurebootKeyDatabase, payloads [][]byte) error {
		panic("unexpected call")
	}))
	s.AddCleanup(daemon.MockFdestateEFISecurebootDBUpdateCleanup(func(st *state.State) error {
		panic("unexpected call")
	}))
	s.AddCleanup(daemon.MockFdestateEFISecurebootDBManagerStartup(func(st *state.State) error {
		panic("unexpected call")
	}))
}

func (s *systemSecurebootSuite) TestEFISecurebootContentType(c *C) {
	s.daemon(c)

	for _, tc := range []struct {
		contentType string
		expectedMsg string
	}{
		{"", "cannot parse content type: mime: no media type"},
		{"text/plain", `unexpected content type: "text/plain"`},
		{"text/plain; charset=utf-8", `unexpected content type: "text/plain; charset=utf-8"`},
		{"application/jsonx", `unexpected content type: "application/jsonx"`},
		{"application/json; charset", "cannot parse content type: mime: invalid media parameter"},
	} {
		body := strings.NewReader(`{"action": "blah"}`)
		req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
		c.Assert(err, IsNil)
		if tc.contentType != "" {
			req.Header.Add("Content-Type", tc.contentType)
		}

		rsp := s.errorReq(c, req, nil, actionIsUnexpected)
		c.Check(rsp.Status, Equals, 400)
		c.Check(rsp.Message, Equals, tc.expectedMsg)
	}
}

func (s *systemSecurebootSuite) TestEFISecurebootContentTypeWithParams(c *C) {
	s.daemon(c)

	body := strings.NewReader(`{"action": "blah"}`)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	req.Header.Add("Content-Type", "application/json; charset=utf-8")

	// reaching action dispatch means the JSON content type was accepted
	rsp := s.errorReq(c, req, nil, actionIsUnexpected)
	c.Assert(rsp.Status, Equals, 400)
	c.Assert(rsp.Message, Equals, `unsupported EFI secure boot action "blah"`)
}

func (s *systemSecurebootSuite) TestEFISecurebootBogusAction(c *C) {
	s.daemon(c)

	body := strings.NewReader(`{"action": "blah"}`)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	req.Header.Add("Content-Type", "application/json")

	rsp := s.errorReq(c, req, nil, actionIsUnexpected)
	c.Assert(rsp.Status, Equals, 400)
	c.Assert(rsp.Message, Equals, `unsupported EFI secure boot action "blah"`)
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateStartup(c *C) {
	s.daemon(c)

	startupCalls := 0
	s.AddCleanup(daemon.MockFdestateEFISecurebootDBManagerStartup(func(st *state.State) error {
		startupCalls++
		return nil
	}))

	body := strings.NewReader(`{"action": "efi-secureboot-update-startup"}`)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.syncReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 200)

	c.Check(startupCalls, Equals, 1)
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBCleanup(c *C) {
	s.daemon(c)

	cleanupCalls := 0
	s.AddCleanup(daemon.MockFdestateEFISecurebootDBUpdateCleanup(func(st *state.State) error {
		cleanupCalls++
		return nil
	}))

	body := strings.NewReader(`{"action": "efi-secureboot-update-db-cleanup"}`)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.syncReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 200)

	c.Check(cleanupCalls, Equals, 1)
}

func (s *systemSecurebootSuite) testEFISecurebootUpdateDBPrepareNoDataForKind(
	c *C,
	kind fdestate.EFISecurebootKeyDatabase,
) {
	s.daemon(c)

	updateKindStr := kind.String()
	body := strings.NewReader(fmt.Sprintf(`{
 "action": "efi-secureboot-update-db-prepare",
 "key-database": "%s"
}`, updateKindStr))
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.errorReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 400)
	c.Check(rsp.Message, Matches, "update payload not provided")
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareNoDataPK(c *C) {
	s.testEFISecurebootUpdateDBPrepareNoDataForKind(c, fdestate.EFISecurebootPK)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareNoDataKEK(c *C) {
	s.testEFISecurebootUpdateDBPrepareNoDataForKind(c, fdestate.EFISecurebootKEK)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareNoDataDB(c *C) {
	s.testEFISecurebootUpdateDBPrepareNoDataForKind(c, fdestate.EFISecurebootDB)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareNoDataDBX(c *C) {
	s.testEFISecurebootUpdateDBPrepareNoDataForKind(c, fdestate.EFISecurebootDBX)
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareBogusDB(c *C) {
	s.daemon(c)

	body := strings.NewReader(`{
 "action": "efi-secureboot-update-db-prepare",
 "key-database": "FOO"
}`)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.errorReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 400)
	c.Check(rsp.Message, Equals, `invalid key database "FOO"`)
}

func (s *systemSecurebootSuite) testEFISecurebootUpdateDBPrepareBadPayloadForKind(
	c *C,
	kind fdestate.EFISecurebootKeyDatabase,
) {
	s.daemon(c)

	updateKindStr := kind.String()
	body := strings.NewReader(fmt.Sprintf(`{
 "action": "efi-secureboot-update-db-prepare",
 "key-database": "%s",
 "payload": "123"
}`, updateKindStr))
	req, err := http.NewRequest("POST", "/v2/system-secureboot", body)
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.errorReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 400)
	c.Check(rsp.Message, Matches, `cannot decode payload: illegal base64 .*`)
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareBadPayloadPK(c *C) {
	s.testEFISecurebootUpdateDBPrepareBadPayloadForKind(c, fdestate.EFISecurebootPK)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareBadPayloadKEK(c *C) {
	s.testEFISecurebootUpdateDBPrepareBadPayloadForKind(c, fdestate.EFISecurebootKEK)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareBadPayloadDB(c *C) {
	s.testEFISecurebootUpdateDBPrepareBadPayloadForKind(c, fdestate.EFISecurebootDB)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareBadPayloadDBX(c *C) {
	s.testEFISecurebootUpdateDBPrepareBadPayloadForKind(c, fdestate.EFISecurebootDBX)
}

func (s *systemSecurebootSuite) testEFISecurebootUpdateDBPrepareHappyForKind(
	c *C,
	kind fdestate.EFISecurebootKeyDatabase,
	multiplePayloads bool,
) {
	s.daemon(c)

	updatePrepareCalls := 0
	s.AddCleanup(daemon.MockFdestateEFISecurebootDBUpdatePrepare(func(st *state.State, db fdestate.EFISecurebootKeyDatabase, payloads [][]byte) error {
		c.Check(db, Equals, kind)
		if multiplePayloads {
			c.Check(payloads, DeepEquals, [][]byte{[]byte("payload2"), []byte("payload3")})
		} else {
			c.Check(payloads, DeepEquals, [][]byte{[]byte("payload")})
		}
		updatePrepareCalls++
		return nil
	}))

	updateKindStr := kind.String()
	bodyRaw := map[string]any{
		"action":       "efi-secureboot-update-db-prepare",
		"key-database": updateKindStr,
	}
	if multiplePayloads {
		bodyRaw["payloads"] = []string{
			base64.StdEncoding.EncodeToString([]byte("payload2")),
			base64.StdEncoding.EncodeToString([]byte("payload3")),
		}
	} else {
		bodyRaw["payload"] = base64.StdEncoding.EncodeToString([]byte("payload"))
	}

	body, err := json.Marshal(bodyRaw)
	c.Assert(err, IsNil)
	req, err := http.NewRequest("POST", "/v2/system-secureboot", bytes.NewReader(body))
	c.Assert(err, IsNil)
	addUcrednet(req, "snap.some-snap.app", 0, "")
	req.Header.Add("Content-Type", "application/json")

	rsp := s.syncReq(c, req, nil, actionIsExpected)
	c.Assert(rsp.Status, Equals, 200)

	c.Check(updatePrepareCalls, Equals, 1)
}

func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyPK(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootPK, false)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyPKMultiple(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootPK, true)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyKEK(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootKEK, false)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyKEKMultiple(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootKEK, true)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyDB(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootDB, false)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyDBMultiple(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootDB, true)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyDBX(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootDBX, false)
}
func (s *systemSecurebootSuite) TestEFISecurebootUpdateDBPrepareHappyDBXMultiple(c *C) {
	s.testEFISecurebootUpdateDBPrepareHappyForKind(c, fdestate.EFISecurebootDBX, true)
}

func (s *systemSecurebootSuite) TestSecurebootRequestValidate(c *C) {
	r := daemon.SecurebootRequest{
		Action: "foo",
	}
	c.Check(r.Validate(), ErrorMatches, `unsupported EFI secure boot action "foo"`)

	r = daemon.SecurebootRequest{
		Action:      "efi-secureboot-update-startup",
		KeyDatabase: "DBX",
	}
	c.Check(r.Validate(), ErrorMatches, `unexpected key database for action "efi-secureboot-update-startup"`)

	r = daemon.SecurebootRequest{
		Action:  "efi-secureboot-update-db-cleanup",
		Payload: "123",
	}
	c.Check(r.Validate(), ErrorMatches, `unexpected payload for action "efi-secureboot-update-db-cleanup"`)

	r = daemon.SecurebootRequest{
		Action:      "efi-secureboot-update-db-prepare",
		KeyDatabase: "FOO",
	}
	c.Check(r.Validate(), ErrorMatches, `invalid key database "FOO"`)

	r = daemon.SecurebootRequest{
		Action:      "efi-secureboot-update-db-prepare",
		KeyDatabase: "DBX",
	}
	c.Check(r.Validate(), ErrorMatches, `update payload not provided`)

	r = daemon.SecurebootRequest{
		Action:      "efi-secureboot-update-db-prepare",
		Payload:     "MAo=",
		Payloads:    []string{"MQo=", "Mgo="},
		KeyDatabase: "DBX",
	}
	c.Check(r.Validate(), ErrorMatches, `both single payload and multiple payloads provided`)

	// valid
	for _, r := range []daemon.SecurebootRequest{{
		Action:      "efi-secureboot-update-db-prepare",
		KeyDatabase: "DBX",
		Payload:     "123",
	}, {
		Action: "efi-secureboot-update-db-cleanup",
	}, {
		Action: "efi-secureboot-update-startup",
	}} {
		c.Logf("testing valid request %+v", r)
		c.Check(r.Validate(), IsNil)
	}
}
