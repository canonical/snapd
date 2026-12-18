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
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 *
 */

package devicemgmtstate_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	. "gopkg.in/check.v1"
	"gopkg.in/tomb.v2"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/client"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/features"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord"
	"github.com/snapcore/snapd/overlord/assertstate"
	"github.com/snapcore/snapd/overlord/auth"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/devicemgmtstate"
	"github.com/snapcore/snapd/overlord/devicemgmtstate/handlers"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/overlord/swfeats/swfeatstest"
	"github.com/snapcore/snapd/snapdenv"
	"github.com/snapcore/snapd/store"
	"github.com/snapcore/snapd/store/storetest"
	"github.com/snapcore/snapd/testutil"
)

func Test(t *testing.T) { TestingT(t) }

var noopTask = func(*state.Task, *tomb.Tomb) error { return nil }

type mockStore struct {
	storetest.Store

	assertionDB *asserts.Database
	assertion   func(assertType *asserts.AssertionType, key []string) (asserts.Assertion, error)

	exchangeMessages    func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error)
	uploadConfdbControl func(ctx context.Context, cc *asserts.ConfdbControl, serial *asserts.Serial) error
}

func (s *mockStore) Assertion(assertType *asserts.AssertionType, key []string, _ *auth.UserState) (asserts.Assertion, error) {
	if s.assertion != nil {
		return s.assertion(assertType, key)
	}

	ref := &asserts.Ref{Type: assertType, PrimaryKey: key}
	return ref.Resolve(s.assertionDB.Find)
}

func (s *mockStore) ExchangeMessages(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
	return s.exchangeMessages(ctx, req)
}

func (s *mockStore) UploadConfdbControl(ctx context.Context, cc *asserts.ConfdbControl, serial *asserts.Serial) error {
	return s.uploadConfdbControl(ctx, cc, serial)
}

type mockDeviceBackend struct {
	serial            func() (*asserts.Serial, error)
	confdbControl     func() (*asserts.ConfdbControl, error)
	signConfdbControl func(groups []any, revision int) (*asserts.ConfdbControl, error)
	sign              func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error)
}

func (m *mockDeviceBackend) Serial() (*asserts.Serial, error) {
	if m.serial != nil {
		return m.serial()
	}

	return nil, state.ErrNoState
}

func (m *mockDeviceBackend) ConfdbControl() (*asserts.ConfdbControl, error) {
	if m.confdbControl != nil {
		return m.confdbControl()
	}

	return nil, state.ErrNoState
}

func (m *mockDeviceBackend) SignConfdbControl(groups []any, revision int) (*asserts.ConfdbControl, error) {
	if m.signConfdbControl != nil {
		return m.signConfdbControl(groups, revision)
	}

	return nil, fmt.Errorf("cannot sign confdb-control without device key")
}

func (m *mockDeviceBackend) SignResponseMessage(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
	return m.sign(accountID, messageID, status, body)
}

type mockMessageHandler struct {
	validate         func(ctx context.Context, st *state.State, msg handlers.RequestMessage) error
	apply            func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error)
	resultFromChange func(ctx context.Context, chg *state.Change) (map[string]any, error)
}

func (h *mockMessageHandler) Validate(ctx context.Context, st *state.State, msg handlers.RequestMessage) error {
	if h.validate != nil {
		return h.validate(ctx, st, msg)
	}

	return nil
}

func (h *mockMessageHandler) Apply(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
	if h.apply != nil {
		return h.apply(ctx, st, msg)
	}

	return "", nil
}

func (h *mockMessageHandler) ResultFromChange(ctx context.Context, chg *state.Change) (map[string]any, error) {
	if h.resultFromChange != nil {
		return h.resultFromChange(ctx, chg)
	}

	return nil, nil
}

func setRemoteMgmtFeatureFlag(c *C, st *state.State, value any) {
	tr := config.NewTransaction(st)
	_, confOption := features.RemoteDeviceManagement.ConfigOption()
	err := tr.Set("core", confOption, value)
	c.Assert(err, IsNil)
	tr.Commit()
}

type deviceMgmtMgrSuite struct {
	testutil.BaseTest

	st         *state.State
	o          *overlord.Overlord
	runner     *state.TaskRunner
	storeStack *assertstest.StoreStack
	mgr        *devicemgmtstate.DeviceMgmtManager
	store      *mockStore
	logbuf     *bytes.Buffer

	serial        *asserts.Serial
	confdbControl *asserts.ConfdbControl
}

var _ = Suite(&deviceMgmtMgrSuite{})

var (
	fixedTestTime    = time.Date(2025, 6, 14, 12, 0, 0, 0, time.UTC)
	testDeviceKey, _ = assertstest.GenerateKey(752)
)

const (
	testDeviceID    = "serial-1.my-model.my-brand"
	testRequestBody = `{"action": "get", "account": "my-brand", "view": "network/wifi-state"}`
)

func (s *deviceMgmtMgrSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)

	dirs.SetRootDir(c.MkDir())
	s.AddCleanup(func() { dirs.SetRootDir("") })

	s.AddCleanup(devicemgmtstate.MockTimeNow(fixedTestTime))

	s.o = overlord.Mock()
	s.st = s.o.State()

	s.st.Lock()
	defer s.st.Unlock()

	s.mockModel()
	s.storeStack = assertstest.NewStoreStack("my-brand", nil)

	db, err := asserts.OpenDatabase(&asserts.DatabaseConfig{
		Backstore: asserts.NewMemoryBackstore(),
		Trusted:   s.storeStack.Trusted,
	})
	c.Assert(err, IsNil)
	c.Assert(db.Add(s.storeStack.StoreAccountKey("")), IsNil)
	assertstate.ReplaceDB(s.st, db)

	s.runner = s.o.TaskRunner()
	s.o.AddManager(s.runner)

	s.mgr = devicemgmtstate.Manager(s.st, s.runner, nil)
	s.o.AddManager(s.mgr)

	err = s.o.StartUp()
	c.Assert(err, IsNil)

	var restoreLogger func()
	s.logbuf, restoreLogger = logger.MockLogger()
	s.AddCleanup(restoreLogger)

	setRemoteMgmtFeatureFlag(c, s.st, true)

	s.store = s.mockStore(func(context.Context, *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(context.Context, *state.State, handlers.RequestMessage) error {
			return nil
		},
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			chg := s.newSubsystemChange(st, msg, func(t *state.Task) {
				t.SetStatus(state.DoneStatus)
			})
			return chg.ID(), nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			return map[string]any{"values": "ok"}, nil
		},
	})

	s.serial = s.makeSerial(c, "serial-1")
	s.confdbControl = s.makeConfdbControl()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign:   s.makeResponseMessage,
	})
}

func (s *deviceMgmtMgrSuite) mockModel() {
	as := assertstest.FakeAssertion(map[string]any{
		"type":         "model",
		"authority-id": "my-brand",
		"series":       "16",
		"brand-id":     "my-brand",
		"model":        "my-model",
		"architecture": "amd64",
		"store":        "my-brand-store",
		"gadget":       "gadget",
		"kernel":       "krnl",
	})

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: as.(*asserts.Model)}
	s.AddCleanup(snapstatetest.MockDeviceContext(deviceCtx))
	s.st.Set("seeded", true)
}

func (s *deviceMgmtMgrSuite) makeSerial(c *C, serial string) *asserts.Serial {
	encDevKey, err := asserts.EncodePublicKey(testDeviceKey.PublicKey())
	c.Assert(err, IsNil)

	as, err := s.storeStack.Sign(asserts.SerialType, map[string]any{
		"authority-id":        "my-brand",
		"brand-id":            "my-brand",
		"model":               "my-model",
		"serial":              serial,
		"device-key":          string(encDevKey),
		"device-key-sha3-384": testDeviceKey.PublicKey().ID(),
		"timestamp":           time.Now().UTC().Format(time.RFC3339),
	}, nil, "")
	c.Assert(err, IsNil)

	return as.(*asserts.Serial)
}

func (s *deviceMgmtMgrSuite) deviceSerial() (*asserts.Serial, error) {
	return s.serial, nil
}

func (s *deviceMgmtMgrSuite) signConfdbControl(groups []any, revision int) (*asserts.ConfdbControl, error) {
	as, err := asserts.SignWithoutAuthority(asserts.ConfdbControlType, map[string]any{
		"brand-id": s.serial.BrandID(),
		"model":    s.serial.Model(),
		"serial":   s.serial.Serial(),
		"revision": strconv.Itoa(revision),
		"groups":   groups,
	}, nil, testDeviceKey)
	if err != nil {
		return nil, err
	}

	return as.(*asserts.ConfdbControl), nil
}

func (s *deviceMgmtMgrSuite) confdbControlFromDB() (*asserts.ConfdbControl, error) {
	a, err := assertstate.DB(s.st).Find(asserts.ConfdbControlType, map[string]string{
		"brand-id": s.serial.BrandID(),
		"model":    s.serial.Model(),
		"serial":   s.serial.Serial(),
	})
	if _, ok := err.(*asserts.NotFoundError); ok {
		return nil, state.ErrNoState
	}
	if err != nil {
		return nil, err
	}

	return a.(*asserts.ConfdbControl), nil
}

func (s *deviceMgmtMgrSuite) makeConfdbControl() *asserts.ConfdbControl {
	return assertstest.FakeAssertion(map[string]any{
		"type":     "confdb-control",
		"brand-id": "my-brand",
		"model":    "my-model",
		"serial":   "serial-1",
		"groups":   []any{},
	}).(*asserts.ConfdbControl)
}

func (s *deviceMgmtMgrSuite) deviceConfdbControl() (*asserts.ConfdbControl, error) {
	return s.confdbControl, nil
}

func (s *deviceMgmtMgrSuite) mockStore(exchangeMessages func(context.Context, *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error)) *mockStore {
	sto := &mockStore{
		assertionDB:      s.storeStack.Database,
		exchangeMessages: exchangeMessages,
	}
	snapstate.ReplaceStore(s.st, sto)
	return sto
}

func (s *deviceMgmtMgrSuite) makeStoreRequestMessage(c *C, accountID, messageID, kind, token string) store.MessageWithToken {
	oneHourAgo := fixedTestTime.Add(-time.Hour)
	tomorrow := oneHourAgo.Add(24 * time.Hour)
	body := []byte(testRequestBody)
	as, err := s.storeStack.Sign(
		asserts.RequestMessageType,
		map[string]any{
			"authority-id": "my-brand",
			"account-id":   accountID,
			"message-id":   messageID,
			"message-kind": kind,
			"devices":      []any{testDeviceID},
			"valid-since":  oneHourAgo.UTC().Format(time.RFC3339),
			"valid-until":  tomorrow.UTC().Format(time.RFC3339),
			"timestamp":    oneHourAgo.UTC().Format(time.RFC3339),
		},
		body, "",
	)
	c.Assert(err, IsNil)

	return store.MessageWithToken{
		Token: token,
		Message: store.Message{
			Format: "assertion",
			Data:   string(asserts.Encode(as)),
		},
	}
}

func (s *deviceMgmtMgrSuite) makeRequestMessage(accountID, messageID, kind string) *handlers.RequestMessage {
	baseID, seqStr, hasSeq := strings.Cut(messageID, "-")
	seqNum := 0
	if hasSeq {
		seqNum, _ = strconv.Atoi(seqStr)
	}

	return &handlers.RequestMessage{
		AccountID:   accountID,
		AuthorityID: "my-brand",
		BaseID:      baseID,
		SeqNum:      seqNum,
		Kind:        kind,
		Devices:     []string{testDeviceID},
		ValidSince:  fixedTestTime,
		ValidUntil:  fixedTestTime.Add(24 * time.Hour),
		Body:        testRequestBody,
	}
}

func (s *deviceMgmtMgrSuite) makeResponseMessage(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
	return assertstest.FakeAssertionWithBody(body, map[string]any{
		"type":        "response-message",
		"account-id":  accountID,
		"message-id":  messageID,
		"device":      testDeviceID,
		"status":      string(status),
		"body-length": strconv.Itoa(len(body)),
	}).(*asserts.ResponseMessage), nil
}

func (s *deviceMgmtMgrSuite) newSubsystemChange(st *state.State, msg handlers.RequestMessage, setTaskState func(t *state.Task)) *state.Change {
	chg := st.NewChange("subsystem", "apply payload")
	handlers.MarkChangeForMessage(chg, msg)

	t := st.NewTask("subsys-task", "subsystem task")
	chg.AddTask(t)
	setTaskState(t)
	t.SetClean()

	return chg
}

func (s *deviceMgmtMgrSuite) settle(c *C) {
	s.st.Unlock()
	defer s.st.Lock()

	err := s.o.Settle(testutil.HostScaledTimeout(5 * time.Second))
	c.Assert(err, IsNil)
}

func (s *deviceMgmtMgrSuite) TestShouldExchangeMessages(c *C) {
	type test struct {
		name             string
		flag             any
		lastExchangeTime time.Time
		readyResponses   map[string]store.Message
		expected         bool
	}

	tooSoon := fixedTestTime.Add(-5 * time.Second)
	enoughTimePassed := fixedTestTime.Add(-2 * devicemgmtstate.DefaultExchangeInterval)

	tests := []test{
		{
			name:             "feature flag off, no responses, too soon",
			flag:             false,
			lastExchangeTime: tooSoon,
		},
		{
			name:             "feature flag off, no responses, enough time passed",
			flag:             false,
			lastExchangeTime: enoughTimePassed,
		},
		{
			name:             "feature flag off, has responses, too soon",
			flag:             false,
			lastExchangeTime: tooSoon,
			readyResponses:   map[string]store.Message{"mesg-1": {}},
		},
		{
			name:             "feature flag off, has responses, enough time passed",
			flag:             false,
			lastExchangeTime: enoughTimePassed,
			readyResponses:   map[string]store.Message{"mesg-1": {}},
			expected:         true,
		},
		{
			name:             "feature flag on, too soon",
			flag:             true,
			lastExchangeTime: tooSoon,
			expected:         false,
		},
		{
			name:             "feature flag on, enough time passed",
			flag:             true,
			lastExchangeTime: enoughTimePassed,
			expected:         true,
		},
		{
			name:             "feature flag check error, has responses, enough time passed",
			flag:             "banana",
			lastExchangeTime: enoughTimePassed,
			readyResponses:   map[string]store.Message{"mesg-1": {}},
			expected:         true,
		},
		{
			name:             "feature flag check error, no responses, enough time passed",
			flag:             "banana",
			lastExchangeTime: enoughTimePassed,
			expected:         false,
		},
	}

	s.st.Lock()
	defer s.st.Unlock()

	for _, tt := range tests {
		cmt := Commentf("%s test", tt.name)

		ms := &devicemgmtstate.DeviceMgmtState{
			Sequences:        make(map[string]*devicemgmtstate.SequenceState),
			ReadyResponses:   tt.readyResponses,
			LastExchangeTime: tt.lastExchangeTime,
		}

		setRemoteMgmtFeatureFlag(c, s.st, tt.flag)

		exchange := s.mgr.ShouldExchangeMessages(ms)
		c.Check(exchange, Equals, tt.expected, cmt)
	}
}

func (s *deviceMgmtMgrSuite) TestShouldExchangeMessagesIntervalOverride(c *C) {
	type test struct {
		name     string
		testing  bool
		env      string
		elapsed  time.Duration
		expected bool
	}

	tests := []test{
		{name: "override, elapsed past override", testing: true, env: "10m", elapsed: 11 * time.Minute, expected: true},
		{name: "override, elapsed before override", testing: true, env: "10m", elapsed: 5 * time.Minute, expected: false},
		{name: "override ignored when not testing", testing: false, env: "10m", elapsed: 11 * time.Minute, expected: false},
		{name: "unparsable uses default", testing: true, env: "banana", elapsed: 11 * time.Minute, expected: false},
		{name: "zero uses default", testing: true, env: "0m", elapsed: 11 * time.Minute, expected: false},
	}

	s.AddCleanup(devicemgmtstate.MockTimeNow(fixedTestTime))
	s.AddCleanup(func() { os.Unsetenv("SNAPD_DEVICE_MGMT_EXCHANGE_INTERVAL") })

	s.st.Lock()
	defer s.st.Unlock()
	setRemoteMgmtFeatureFlag(c, s.st, true)

	for _, tt := range tests {
		cmt := Commentf("%s test", tt.name)

		restore := snapdenv.MockTesting(tt.testing)
		c.Assert(os.Setenv("SNAPD_DEVICE_MGMT_EXCHANGE_INTERVAL", tt.env), IsNil, cmt)

		ms := &devicemgmtstate.DeviceMgmtState{
			Sequences:        make(map[string]*devicemgmtstate.SequenceState),
			LastExchangeTime: fixedTestTime.Add(-tt.elapsed),
		}
		c.Check(s.mgr.ShouldExchangeMessages(ms), Equals, tt.expected, cmt)

		restore()
	}
}

func (s *deviceMgmtMgrSuite) TestEnsureOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)

	chg := changes[0]
	c.Check(chg.Summary(), Equals, "Process device management messages")

	tasks := chg.Tasks()
	c.Assert(tasks, HasLen, 2)

	exchange := tasks[0]
	c.Check(exchange.Kind(), Equals, "exchange-mgmt-messages")
	c.Check(exchange.Summary(), Equals, "Exchange messages with the Store")

	dispatch := tasks[1]
	c.Check(dispatch.Kind(), Equals, "dispatch-mgmt-messages")
	c.Check(dispatch.Summary(), Equals, "Dispatch message(s) to subsystems")
	c.Check(dispatch.WaitTasks(), DeepEquals, []*state.Task{exchange})
}

func (s *deviceMgmtMgrSuite) TestEnsureDoesNotScheduleExchangeBeforeSeeding(c *C) {
	for _, seeded := range []any{nil, false} {
		s.st.Lock()
		s.st.Set("seeded", seeded)
		s.st.Unlock()

		err := s.mgr.Ensure()
		c.Assert(err, IsNil)

		s.st.Lock()
		changes := changesOfKind(s.st.Changes(), "device-management-exchange")
		s.st.Unlock()
		c.Check(changes, HasLen, 0)
	}
}

func (s *deviceMgmtMgrSuite) TestEnsureChangeAlreadyInFlight(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	expired := fixedTestTime.Add(-2 * devicemgmtstate.DefaultExchangeInterval)
	ms := &devicemgmtstate.DeviceMgmtState{
		LastExchangeTime: expired,
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("device-management-exchange", "Process device management messages")
	chg.SetStatus(state.DoingStatus)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].ID(), Equals, chg.ID())
}

func (s *deviceMgmtMgrSuite) TestEnsureFeatureDisabled(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	setRemoteMgmtFeatureFlag(c, s.st, false)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestEnsureFeatureDisabledWithReadyResponses(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	setRemoteMgmtFeatureFlag(c, s.st, false)

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		c.Check(req.Limit, Equals, 0)
		c.Check(req.Messages, HasLen, 1)

		return &store.MessageExchangeResponse{}, nil
	})

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: make(map[string]*devicemgmtstate.SequenceState),
		ReadyResponses: map[string]store.Message{
			"operator/someId": {Format: "assertion", Data: "response-data"},
		},
	}
	s.mgr.SetState(ms)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Err(), IsNil)

	c.Assert(changes[0].Tasks(), HasLen, 2)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.LastReceivedToken, Equals, "")
	c.Check(ms.ReadyResponses, HasLen, 0)
	c.Check(ms.Sequences, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestEnsureLoopLogging(c *C) {
	swfeatstest.CheckEnsureLoopLogging("devicemgmtmgr.go", c, false)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesFetchOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		c.Check(req.After, Equals, "")
		c.Check(req.Limit, Equals, devicemgmtstate.DefaultExchangeLimit)
		c.Check(req.Messages, HasLen, 0)

		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "someId", "test-kind", "token-123"),
			},
			HasPendingMessages: true,
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.LastReceivedToken, Equals, "token-123")
	c.Check(ms.LastExchangeTime.IsZero(), Equals, false)
	c.Assert(ms.Sequences, HasLen, 1)
	c.Assert(ms.Sequences["operator/someId"].Messages, HasLen, 1)

	msg := ms.Sequences["operator/someId"].Messages[0]
	c.Check(msg.BaseID, Equals, "someId")
	c.Check(msg.SeqNum, Equals, 0)
	c.Check(msg.AccountID, Equals, "operator")
	c.Check(msg.AuthorityID, Equals, "my-brand")
	c.Check(msg.Kind, Equals, "test-kind")
	c.Check(msg.Devices, DeepEquals, []string{testDeviceID})
	c.Check(msg.Body, Equals, testRequestBody)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesReplyOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		c.Check(req.After, Equals, "token-123")
		c.Check(req.Limit, Equals, 10)
		c.Check(req.Messages, HasLen, 1)

		return &store.MessageExchangeResponse{
			Messages:           []store.MessageWithToken{},
			HasPendingMessages: false,
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences:         make(map[string]*devicemgmtstate.SequenceState),
		LastReceivedToken: "token-123",
		ReadyResponses: map[string]store.Message{
			"operator/someId": {Format: "assertion", Data: "response-data"},
		},
	}
	s.mgr.SetState(ms)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.LastReceivedToken, Equals, "")
	c.Check(ms.ReadyResponses, HasLen, 0)
	c.Check(ms.Sequences, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesSequenceLRUOrdering(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "seqA-1", "test-kind", "token-seqA-1"),
				s.makeStoreRequestMessage(c, "operator", "seqB-1", "test-kind", "token-seqB-1"),
				s.makeStoreRequestMessage(c, "operator", "uns7", "test-kind", "token-uns1"),
				s.makeStoreRequestMessage(c, "other-operator", "seqA-1", "test-kind", "dcf57d4f5d"),
				s.makeStoreRequestMessage(c, "operator", "seqB-2", "test-kind", "token-seqB-2"),
				s.makeStoreRequestMessage(c, "operator", "seqC-1", "test-kind", "token-seqC-1"),
				s.makeStoreRequestMessage(c, "other-operator", "seqA-2", "test-kind", "e8f566b974"),
				s.makeStoreRequestMessage(c, "operator", "seqA-2", "test-kind", "token-seqA-2"),
				s.makeStoreRequestMessage(c, "operator", "uns8", "test-kind", "token-uns2"),
			},
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.SequenceLRU, DeepEquals, []string{
		"operator/seqB",
		"operator/seqC",
		"other-operator/seqA",
		"operator/seqA",
	})
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesInvalidMessage(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				{
					Token: "token-123",
					Message: store.Message{
						Format: "assertion",
						Data:   "not-an-assertion",
					},
				},
			},
			HasPendingMessages: true,
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	c.Check(s.logbuf.String(), testutil.Contains, "cannot parse request-message with token token-123")

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.LastReceivedToken, Equals, "token-123")
	c.Check(ms.Sequences, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesDuplicateMessage(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		msg := s.makeStoreRequestMessage(c, "operator", "someId", "test-kind", "token-1")
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				msg,
				{Token: "token-2", Message: msg.Message},
			},
			HasPendingMessages: true,
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	// The duplicate should have been dropped, leaving one message in the sequence.
	c.Assert(ms.Sequences["operator/someId"].Messages, HasLen, 1)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesDuplicateSequencedMessagePastApplied(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	// Set state as it would appear after message operator/seqA-2 has been fully processed.
	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	ms.Sequences["operator/seqA"] = &devicemgmtstate.SequenceState{Applied: 2}
	ms.SequenceLRU = []string{"operator/seqA"}
	ms.LastReceivedToken = "token-2"
	s.mgr.SetState(ms)

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		c.Check(req.After, Equals, "token-2") // Ack receipt of operator/seqA-2

		// Redeliver operator/seqA-2.
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "seqA-2", "test-kind", "token-2"),
			},
			HasPendingMessages: true,
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)

	// The redelivered message must be dropped.
	c.Assert(ms.Sequences["operator/seqA"].Messages, HasLen, 0)
	c.Check(ms.Sequences["operator/seqA"].Applied, Equals, 2)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesDeviceNotSeeded(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.AddCleanup(snapstatetest.MockDeviceContext(nil))
	s.st.Set("seeded", false)

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		c.Error("call not expected")
		return nil, fmt.Errorf("call not expected")
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesStoreError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return nil, fmt.Errorf("network timeout")
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	c.Assert(changes[0].Err(), ErrorMatches, "(?s).*network timeout.*")
	c.Assert(changes[0].Tasks(), HasLen, 2)
}

func (s *deviceMgmtMgrSuite) TestDoExchangeMessagesIdempotent(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "someId", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Assert(ms.Sequences["operator/someId"].Messages, HasLen, 1)

	// Advance time past the exchange interval to trigger a second exchange.
	s.AddCleanup(devicemgmtstate.MockTimeNow(fixedTestTime.Add(2 * devicemgmtstate.DefaultExchangeInterval)))

	s.settle(c)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Assert(ms.Sequences["operator/someId"].Messages, HasLen, 1)
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesUnsequenced(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	// Exchange 1: receive operator/msg1 only so it gets dispatched.
	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	// Exchange 2: operator/msg1 is dedup'd by exchange. operator/msg2 and operator/msg3 are new.
	// other-operator/msg1 shares the same message ID as operator/msg1,
	// but must not be treated as a duplicate of it.
	s.AddCleanup(devicemgmtstate.MockTimeNow(fixedTestTime.Add(2 * devicemgmtstate.DefaultExchangeInterval)))

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "test-kind", "token-2"),
				s.makeStoreRequestMessage(c, "operator", "msg3", "test-kind", "token-3"),
				s.makeStoreRequestMessage(c, "other-operator", "msg1", "test-kind", "a7eae921c3"),
			},
		}, nil
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 2)

	ti := buildTaskIndex(c, changes[1])
	assertMessagesDispatched(c, ti,
		[]string{"operator/msg2", "operator/msg3", "other-operator/msg1"}, "unsequenced",
	)
	assertMessagesNotDispatched(c, ti, []string{"operator/msg1"}, "unsequenced")

	waitOn := map[string]string{
		"operator/msg2":       "<dispatch>",
		"operator/msg3":       "<dispatch>",
		"other-operator/msg1": "<dispatch>",
	}
	assertMessagesWaitOn(c, ti, waitOn, "unsequenced")
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesSequenced(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	makeRequestMessage := func(accountID, messageID, kind string, dispatched bool) *handlers.RequestMessage {
		msg := s.makeRequestMessage(accountID, messageID, kind)
		msg.ReceiveTime = fixedTestTime.Add(6 * time.Hour)
		msg.Dispatched = dispatched
		return msg
	}

	type test struct {
		name            string
		sequences       map[string]int // last applied message per sequence
		pendingRequests []*handlers.RequestMessage
		expectedChain   map[string]string
	}

	tests := []test{
		{
			name: "consecutive from start",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-1", "test-kind", false),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
				makeRequestMessage("operator", "seqA-3", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-1": "<dispatch>",
				"operator/seqA-2": "operator/seqA-1",
				"operator/seqA-3": "operator/seqA-2",
			},
		},
		{
			name: "gap stops chaining",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-1", "test-kind", false),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
				makeRequestMessage("operator", "seqA-4", "test-kind", false), // 3 is missing
				makeRequestMessage("operator", "seqA-5", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-1": "<dispatch>",
				"operator/seqA-2": "operator/seqA-1",
			},
		},
		{
			name:      "resume from last message applied",
			sequences: map[string]int{"operator/seqA": 2},
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-3", "test-kind", false),
				makeRequestMessage("operator", "seqA-4", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-3": "<dispatch>",
				"operator/seqA-4": "operator/seqA-3",
			},
		},
		{
			name: "no dispatchable messages",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-5", "test-kind", false), // can't start here
			},
		},
		{
			name:      "already dispatched skipped",
			sequences: map[string]int{"operator/seqA": 1},
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-1", "test-kind", true), // already dispatched
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
				makeRequestMessage("operator", "seqA-3", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-2": "<dispatch>",
				"operator/seqA-3": "operator/seqA-2",
			},
		},
		{
			name: "message with final status is skipped and blocks successor",
			pendingRequests: []*handlers.RequestMessage{
				func() *handlers.RequestMessage {
					msg := makeRequestMessage("operator", "seqA-1", "test-kind", false)
					msg.ResponseStatus = asserts.MessageStatusRejected
					return msg
				}(),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
			},
			expectedChain: map[string]string{},
		},
		{
			name: "mixed sequenced and unsequenced",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "uns1", "test-kind", false),
				makeRequestMessage("operator", "uns2", "test-kind", false),
				makeRequestMessage("operator", "seqA-1", "test-kind", false),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/uns1":   "<dispatch>",
				"operator/uns2":   "<dispatch>",
				"operator/seqA-1": "<dispatch>",
				"operator/seqA-2": "operator/seqA-1",
			},
		},
		{
			name: "multiple independent sequences",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-1", "test-kind", false),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
				makeRequestMessage("operator", "seqB-1", "test-kind", false),
				makeRequestMessage("operator", "seqB-2", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-1": "<dispatch>",
				"operator/seqA-2": "operator/seqA-1",
				"operator/seqB-1": "<dispatch>",
				"operator/seqB-2": "operator/seqB-1",
			},
		},
		{
			name: "same sequence ID from different accounts stays independent",
			pendingRequests: []*handlers.RequestMessage{
				makeRequestMessage("operator", "seqA-1", "test-kind", false),
				makeRequestMessage("operator", "seqA-2", "test-kind", false),
				makeRequestMessage("other-operator", "seqA-1", "test-kind", false),
				makeRequestMessage("other-operator", "seqA-2", "test-kind", false),
			},
			expectedChain: map[string]string{
				"operator/seqA-1":       "<dispatch>",
				"operator/seqA-2":       "operator/seqA-1",
				"other-operator/seqA-1": "<dispatch>",
				"other-operator/seqA-2": "other-operator/seqA-1",
			},
		},
	}

	for _, tt := range tests {
		cmt := Commentf("%s test", tt.name)

		sequences := make(map[string]*devicemgmtstate.SequenceState)
		for _, msg := range tt.pendingRequests {
			seqKey := msg.SeqKey()
			if sequences[seqKey] == nil {
				sequences[seqKey] = &devicemgmtstate.SequenceState{}
			}

			sequences[seqKey].Messages = append(sequences[seqKey].Messages, msg)
		}

		sequenceLRU := make([]string, 0)
		for seqKey, lastApplied := range tt.sequences {
			sequences[seqKey].Applied = lastApplied
			sequenceLRU = append(sequenceLRU, seqKey)
		}

		ms := &devicemgmtstate.DeviceMgmtState{
			Sequences:      sequences,
			SequenceLRU:    sequenceLRU,
			ReadyResponses: make(map[string]store.Message),
		}
		s.mgr.SetState(ms)

		chg := s.st.NewChange("test", "test change")
		dispatchTask := s.st.NewTask("dispatch-mgmt-messages", "test dispatch-messages task")
		chg.AddTask(dispatchTask)

		alreadyDispatched := make(map[string]bool)
		for _, msg := range tt.pendingRequests {
			if msg.Dispatched {
				alreadyDispatched[msg.Key()] = true
			}
		}

		s.st.Unlock()
		err := s.mgr.DoDispatchMessages(dispatchTask, &tomb.Tomb{})
		s.st.Lock()
		c.Assert(err, IsNil, cmt)

		ms, err = s.mgr.GetState()
		c.Assert(err, IsNil, cmt)

		var notDispatched []string
		dispatched := make([]string, 0, len(tt.expectedChain))
		for _, seq := range ms.Sequences {
			for _, msg := range seq.Messages {
				_, inChain := tt.expectedChain[msg.Key()]
				if inChain {
					dispatched = append(dispatched, msg.Key())
				} else {
					notDispatched = append(notDispatched, msg.Key())
				}

				c.Check(msg.Dispatched, Equals, alreadyDispatched[msg.Key()] || inChain, Commentf("%s: %s", tt.name, msg.Key()))
			}
		}

		ti := buildTaskIndex(c, chg)
		assertMessagesDispatched(c, ti, dispatched, tt.name)
		assertMessagesNotDispatched(c, ti, notDispatched, tt.name)
		assertMessagesWaitOn(c, ti, tt.expectedChain, tt.name)
	}
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesEvictedSequenceRejected(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	const maxSequences = 4
	s.AddCleanup(devicemgmtstate.MockMaxSequences(maxSequences))

	// operator/seq0 has already had all its messages processed in prior changes.
	s.mgr.SetState(&devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/seq0": {Applied: 12},
		},
		SequenceLRU:    []string{"operator/seq0"},
		ReadyResponses: make(map[string]store.Message),
	})

	// operator/seqA and operator/seqB are the oldest sequences with pending messages.
	// Each gets 2 messages to verify the 2nd is dropped on eviction.
	messages := []store.MessageWithToken{
		s.makeStoreRequestMessage(c, "operator", "seqA-1", "test-kind", "token-seqA-1"),
		s.makeStoreRequestMessage(c, "operator", "seqA-2", "test-kind", "token-seqA-2"),
		s.makeStoreRequestMessage(c, "operator", "seqB-1", "test-kind", "token-seqB-1"),
		s.makeStoreRequestMessage(c, "operator", "seqB-2", "test-kind", "token-seqB-2"),
	}
	for i := 3; i <= maxSequences+2; i++ {
		baseID := fmt.Sprintf("seq%c", rune('A'+i-1)) // sequences seqC to seqF
		messages = append(messages,
			s.makeStoreRequestMessage(c, "operator", fmt.Sprintf("%s-1", baseID), "test-kind", fmt.Sprintf("token-%s-1", baseID)),
		)
	}

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{Messages: messages}, nil
	})

	signed := make(map[string]asserts.MessageStatus)
	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			signed[messageID] = status

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	var msAfterExchange, msAfterDispatch *devicemgmtstate.DeviceMgmtState
	s.st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
		if new != state.DoneStatus {
			return false
		}

		switch t.Kind() {
		case "exchange-mgmt-messages":
			msAfterExchange, _ = s.mgr.GetState()
		case "dispatch-mgmt-messages":
			msAfterDispatch, _ = s.mgr.GetState()
			return true
		}

		return false
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	ti := buildTaskIndex(c, changes[0])

	// After exchange: nothing evicted yet, LRU reflects arrival order.
	c.Assert(msAfterExchange, NotNil)
	c.Check(msAfterExchange.SequenceLRU, DeepEquals, []string{
		"operator/seq0", "operator/seqA", "operator/seqB", "operator/seqC",
		"operator/seqD", "operator/seqE", "operator/seqF",
	})

	// After dispatch: operator/seq0 evicted immediately (empty, no message to reject).
	// seqA and seqB are rejected and trimmed.
	c.Assert(msAfterDispatch, NotNil)
	c.Check(msAfterDispatch.Sequences["operator/seq0"], IsNil)
	c.Check(ti.queue["operator/seq0"], IsNil)

	seqA := msAfterDispatch.Sequences["operator/seqA"]
	c.Assert(seqA.Messages, HasLen, 1, Commentf("the 2nd message in operator/seqA should have been deleted"))
	c.Check(seqA.Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(seqA.Messages[0].ResponseBody["message"], Equals, "cannot process message: sequence evicted due to capacity limits")

	c.Check(ti.validate["operator/seqA-1"], IsNil)
	c.Check(ti.apply["operator/seqA-1"], IsNil)
	c.Check(ti.queue["operator/seqA-1"], NotNil)

	seqB := msAfterDispatch.Sequences["operator/seqB"]
	c.Assert(seqB.Messages, HasLen, 1, Commentf("the 2nd message in operator/seqB should have been deleted"))
	c.Check(seqB.Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)

	c.Check(msAfterDispatch.SequenceLRU, DeepEquals, []string{
		"operator/seqA", "operator/seqB", "operator/seqC", "operator/seqD",
		"operator/seqE", "operator/seqF",
	})

	// Eventually: rejection responses signed and both sequences evicted.
	c.Check(signed["seqA-1"], Equals, asserts.MessageStatusRejected)
	c.Check(signed["seqB-1"], Equals, asserts.MessageStatusRejected)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.Sequences["operator/seqA"], IsNil)
	c.Check(ms.Sequences["operator/seqB"], IsNil)
	c.Check(ms.SequenceLRU, DeepEquals, []string{
		"operator/seqC", "operator/seqD", "operator/seqE", "operator/seqF",
	})
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesBlockedSequenceRejected(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	const maxBlockedMessagesPerSequence = 4
	s.AddCleanup(devicemgmtstate.MockMaxBlockedMessagesPerSequence(maxBlockedMessagesPerSequence))

	// Build a sequence stuck at a gap: seqNum 1 is missing, messages start at 2.
	messages := make([]store.MessageWithToken, maxBlockedMessagesPerSequence+1)
	for i := range messages {
		seqNum := i + 2
		messages[i] = s.makeStoreRequestMessage(c, "operator", fmt.Sprintf("seqA-%d", seqNum), "test-kind", fmt.Sprintf("token-seqA-%d", seqNum))
	}

	s.mockStore(func(ctx context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{Messages: messages}, nil
	})

	signed := make(map[string]asserts.MessageStatus)
	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			signed[messageID] = status

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	var msAfterDispatch *devicemgmtstate.DeviceMgmtState
	s.st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
		if t.Kind() != "dispatch-mgmt-messages" || new != state.DoneStatus {
			return false
		}

		msAfterDispatch, _ = s.mgr.GetState()
		return true
	})

	s.settle(c)

	// After dispatch: rejected and trimmed, but not yet evicted.
	c.Assert(msAfterDispatch, NotNil)
	seqA := msAfterDispatch.Sequences["operator/seqA"]
	c.Assert(seqA, NotNil)
	c.Assert(seqA.Messages, HasLen, 1, Commentf("remaining messages should have been deleted"))
	c.Check(seqA.Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(seqA.Messages[0].ResponseBody["message"], Equals, "cannot process message: too many messages waiting on missing predecessors in sequence")
	c.Check(msAfterDispatch.SequenceLRU, DeepEquals, []string{"operator/seqA"})

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	ti := buildTaskIndex(c, changes[0])
	c.Check(ti.queue["operator/seqA-2"], NotNil)
	c.Check(ti.validate["operator/seqA-2"], IsNil)
	c.Check(ti.apply["operator/seqA-2"], IsNil)

	// Eventually: response queued and sequence evicted.
	c.Check(signed["seqA-2"], Equals, asserts.MessageStatusRejected)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.Sequences["operator/seqA"], IsNil)
	c.Check(ms.SequenceLRU, HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesIdempotent(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	const maxBlockedMessagesPerSequence = 1
	s.AddCleanup(devicemgmtstate.MockMaxBlockedMessagesPerSequence(maxBlockedMessagesPerSequence))

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "msg1", "test-kind"),
				},
			},
			"operator/msg2": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "msg2", "test-kind"),
				},
			},
			"operator/seqA": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "seqA-6", "test-kind"),
					s.makeRequestMessage("operator", "seqA-7", "test-kind"),
				},
			},
		},
		SequenceLRU: []string{"operator/seqA"},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	for i := 1; i <= 3; i++ {
		t := s.st.NewTask("dispatch-mgmt-messages", fmt.Sprintf("test dispatch %d", i))
		chg.AddTask(t)
	}

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Assert(chg.Tasks(), HasLen, 10)

	ti := buildTaskIndex(c, chg)
	// Successful messages have 3 tasks each
	c.Check(ti.validate["operator/msg1"], NotNil)
	c.Check(ti.apply["operator/msg1"], NotNil)
	c.Check(ti.queue["operator/msg1"], NotNil)
	c.Check(ti.validate["operator/msg2"], NotNil)
	c.Check(ti.apply["operator/msg2"], NotNil)
	c.Check(ti.queue["operator/msg2"], NotNil)

	// Rejected sequence only has 1 queue-mgmt-response
	c.Check(ti.validate["operator/seqA-6"], IsNil)
	c.Check(ti.apply["operator/seqA-6"], IsNil)
	c.Check(ti.queue["operator/seqA-6"], NotNil)
	c.Check(ti.validate["operator/seqA-7"], IsNil)
	c.Check(ti.apply["operator/seqA-7"], IsNil)
	c.Check(ti.queue["operator/seqA-7"], IsNil)
}

func (s *deviceMgmtMgrSuite) TestDoDispatchMessagesLaneIsolation(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "test-kind", "token-2"),
			},
		}, nil
	})

	// Override validate to simulate an internal error for operator/msg1,
	// causing the task runner to put msg1's chain in error/hold.
	s.runner.AddHandler("validate-mgmt-message", func(t *state.Task, _ *tomb.Tomb) error {
		t.State().Lock()
		defer t.State().Unlock()

		var key string
		err := t.Get(devicemgmtstate.TaskMessageKey, &key)
		c.Assert(err, IsNil)

		if key == "operator/msg1" {
			return fmt.Errorf("internal error: unexpected state for msg1")
		}

		return nil
	}, nil)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	ti := buildTaskIndex(c, changes[0])

	// operator/msg1's chain is held due to the validate task's error.
	c.Check(ti.validate["operator/msg1"].Status(), Equals, state.ErrorStatus)
	c.Check(ti.apply["operator/msg1"].Status(), Equals, state.HoldStatus)
	c.Check(ti.queue["operator/msg1"].Status(), Equals, state.HoldStatus)

	// operator/msg2's chain completes independently.
	c.Check(ti.validate["operator/msg2"].Status(), Equals, state.DoneStatus)
	c.Check(ti.apply["operator/msg2"].Status(), Equals, state.DoneStatus)
	c.Check(ti.queue["operator/msg2"].Status(), Equals, state.DoneStatus)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/msg2"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("apply-mgmt-message", noopTask, nil)
	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatus("")) // message wasn't rejected
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageAccountKeyFetchedFromStoreOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	// Remove the account key from the local DB so ensureAccountKey must fetch.
	db, err := asserts.OpenDatabase(&asserts.DatabaseConfig{
		Backstore: asserts.NewMemoryBackstore(),
		Trusted:   s.storeStack.Trusted,
	})
	c.Assert(err, IsNil)
	assertstate.ReplaceDB(s.st, db)

	s.AddCleanup(devicemgmtstate.MockFetchAccountKey(func(_ *state.State, _ int, _ string) error {
		err := db.Add(s.storeStack.StoreAccountKey(""))
		c.Assert(err, IsNil)
		return nil
	}))

	s.runner.AddHandler("apply-mgmt-message", noopTask, nil)
	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatus("")) // message wasn't rejected
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageBadRawAssertion(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	reqMsg := s.makeRequestMessage("operator", "msg1", "test-kind")
	reqMsg.ValidSince = fixedTestTime.Add(-time.Hour)
	reqMsg.Body = `{"action": "get"}`
	reqMsg.RawAssertion = []byte("not a valid assertion")

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{reqMsg},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("validate-mgmt-message", "validate msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody["message"], Equals, "cannot decode message: assertion content/signature separator not found")
}

// validateWithoutAccountKey runs a message through validation with the signing
// key missing from the DB and the store fetch failing with fetchErr.
func (s *deviceMgmtMgrSuite) validateWithoutAccountKey(c *C, fetchErr error) (int, *handlers.RequestMessage) {
	s.st.Lock()
	defer s.st.Unlock()

	sto := s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	// Remove the account key from the local DB so ensureAccountKey reaches the fetch.
	db, err := asserts.OpenDatabase(&asserts.DatabaseConfig{
		Backstore: asserts.NewMemoryBackstore(),
		Trusted:   s.storeStack.Trusted,
	})
	c.Assert(err, IsNil)
	assertstate.ReplaceDB(s.st, db)

	fetchCalls := 0
	sto.assertion = func(*asserts.AssertionType, []string) (asserts.Assertion, error) {
		fetchCalls++
		return nil, fetchErr
	}
	s.AddCleanup(devicemgmtstate.MockTaskMaxRetryDelay(time.Millisecond))
	s.AddCleanup(devicemgmtstate.MockTaskMaxRetryAttempts(10))

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	return fetchCalls, ms.Sequences["operator/msg1"].Messages[0]
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageFetchAccountKeyTooManyRequestsRetries(c *C) {
	fetchCalls, msg := s.validateWithoutAccountKey(c, store.ErrTooManyRequests)

	// Ten retries plus the final attempt.
	c.Check(fetchCalls, Equals, 11)
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusError)
	c.Check(msg.ResponseBody["message"], Equals, "cannot fetch signing key: too many requests")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageFetchAccountKeyPermanentErrorNotRetried(c *C) {
	fetchCalls, msg := s.validateWithoutAccountKey(c, &store.UnexpectedHTTPStatusError{
		OpSummary:  "fetch assertion",
		StatusCode: 400,
		Method:     "GET",
	})

	c.Check(fetchCalls, Equals, 1)
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusError)
	c.Check(msg.ResponseBody["message"], testutil.Contains, "cannot fetch signing key: cannot fetch assertion: got unexpected HTTP status code 400")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageBadSignature(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	storeMsg := s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1")
	reqMsg, err := devicemgmtstate.ParseRequestMessage(storeMsg.Message)
	c.Assert(err, IsNil)

	// tamper the raw assertion body
	c.Assert(bytes.Contains(reqMsg.RawAssertion, []byte(testRequestBody)), Equals, true)
	tamperedBody := strings.Replace(testRequestBody, `"get"`, `"set"`, 1)
	reqMsg.RawAssertion = bytes.Replace(reqMsg.RawAssertion, []byte(testRequestBody), []byte(tamperedBody), 1)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {Messages: []*handlers.RequestMessage{reqMsg}},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("validate-mgmt-message", "validate msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody["message"], Equals,
		"cannot verify message signature: failed signature verification: openpgp: invalid signature: hash tag doesn't match")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageDeviceNotTargeted(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: func() (*asserts.Serial, error) { return s.makeSerial(c, "other-serial"), nil },
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody["message"], Equals, "cannot process message: not intended for device other-serial.my-model.my-brand")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageExpired(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.AddCleanup(devicemgmtstate.MockTimeNow(fixedTestTime.Add(48 * time.Hour)))

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody["message"], Equals, "cannot process message: not valid at 2025-06-16T12:00:00Z")
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageUnknownKind(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "unknown-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody["message"], Equals, `cannot find handler for message kind "unknown-kind"`)
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageUnauthorized(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(context.Context, *state.State, handlers.RequestMessage) error {
			return &handlers.Error{
				Kind: client.ErrorKindOptionNotAvailable,
				Err: &handlers.UnauthorizedError{
					Err: fmt.Errorf(`cannot perform action: operator "alice" is not authorized`),
				},
			}
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusUnauthorized)
	c.Check(msg.ResponseBody, DeepEquals, map[string]any{
		"kind":    "option-not-available",
		"message": `cannot perform action: operator "alice" is not authorized`,
	})
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageHandlerError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(context.Context, *state.State, handlers.RequestMessage) error {
			return fmt.Errorf("cannot validate message: invalid payload")
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(msg.ResponseBody, DeepEquals, map[string]any{"message": "cannot validate message: invalid payload"})
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageIdempotent(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	// Prevent FetchAccountKey from dropping the state lock, which would let the
	// concurrent retry tasks race past the idempotency guard.
	s.AddCleanup(devicemgmtstate.MockFetchAccountKey(func(_ *state.State, _ int, _ string) error {
		return nil
	}))

	validateCalls := 0
	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(context.Context, *state.State, handlers.RequestMessage) error {
			validateCalls++
			return fmt.Errorf("cannot validate message: invalid payload")
		},
	})

	storeMsg := s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1")
	reqMsg, err := devicemgmtstate.ParseRequestMessage(storeMsg.Message)
	c.Assert(err, IsNil)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{reqMsg},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	for i := 1; i <= 3; i++ {
		t := s.st.NewTask("validate-mgmt-message", fmt.Sprintf("validate msg1 attempt %d", i))
		t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
		chg.AddTask(t)
	}

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Check(validateCalls, Equals, 1)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageConcurrentWriteAfterFetch(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "unknown-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "unknown-kind", "token-2"),
			},
		}, nil
	})

	firstCall := true
	s.AddCleanup(devicemgmtstate.MockFetchAccountKey(func(st *state.State, _ int, _ string) error {
		if firstCall {
			firstCall = false
			// Wait for the other lane's full write before resuming.
			lane2Done := make(chan struct{})
			st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
				if t.Kind() == "validate-mgmt-message" && new == state.DoneStatus {
					close(lane2Done)
					return true
				}
				return false
			})

			st.Unlock()
			<-lane2Done
			st.Lock()
		}
		return nil
	}))

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences["operator/msg1"].Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(ms.Sequences["operator/msg2"].Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageConcurrentWriteAfterValidate(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "test-kind", "token-2"),
			},
		}, nil
	})

	firstCall := true
	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(ctx context.Context, st *state.State, _ handlers.RequestMessage) error {
			if firstCall {
				firstCall = false
				// Wait for the other lane's full write before resuming.
				lane2Done := make(chan struct{})
				st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
					if t.Kind() == "validate-mgmt-message" && new == state.DoneStatus {
						close(lane2Done)
						return true
					}
					return false
				})

				st.Unlock()
				<-lane2Done
				st.Lock()
			}

			return fmt.Errorf("cannot validate message: rejected")
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences["operator/msg1"].Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
	c.Check(ms.Sequences["operator/msg2"].Messages[0].ResponseStatus, Equals, asserts.MessageStatusRejected)
}

func (s *deviceMgmtMgrSuite) TestDoValidateMessageRetriesOnContextCancellation(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	tb := &tomb.Tomb{}
	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(context.Context, *state.State, handlers.RequestMessage) error {
			// Kill the tomb mid-call to simulate a shutdown or abort racing
			// with this handler call.
			tb.Kill(fmt.Errorf("shutting down"))
			return nil
		},
	})

	storeMsg := s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1")
	reqMsg, err := devicemgmtstate.ParseRequestMessage(storeMsg.Message)
	c.Assert(err, IsNil)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{reqMsg},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("validate-mgmt-message", "validate msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err = s.mgr.DoValidateMessage(t, tb)
	s.st.Lock()

	c.Assert(err, FitsTypeOf, &state.Retry{})
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ApplyChangeID, Not(Equals), "")

	applyChg := s.st.Change(msg.ApplyChangeID)
	c.Assert(applyChg, Not(IsNil))
	key, ok := handlers.ChangeMessageKey(applyChg)
	c.Check(ok, Equals, true)
	c.Check(key, Equals, msg.Key())
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageSkipIfAlreadyFailed(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("validate-mgmt-message", func(t *state.Task, _ *tomb.Tomb) error {
		t.State().Lock()
		defer t.State().Unlock()

		var key string
		err := t.Get(devicemgmtstate.TaskMessageKey, &key)
		c.Assert(err, IsNil)

		ms, err := s.mgr.GetState()
		c.Assert(err, IsNil)

		ms.Sequences[key].Messages[0].ResponseStatus = asserts.MessageStatusRejected
		ms.Sequences[key].Messages[0].ResponseBody = map[string]any{
			"message": "cannot process message: not intended for device serial-1.my-model.my-brand",
		}

		s.mgr.SetState(ms)

		return nil
	}, nil)

	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(context.Context, *state.State, handlers.RequestMessage) (string, error) {
			c.Error("apply call not expected for already-failed message")
			return "", nil
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ApplyChangeID, Equals, "")
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusRejected)
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageNoHandlerForMessageKind(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	reqMsg := s.makeRequestMessage("operator", "msg1", "unknown-kind")
	reqMsg.Body = `{"action": "get"}`

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{reqMsg},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("apply-mgmt-message", "apply message with unknown kind")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ApplyChangeID, Equals, "")
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusError)
	c.Check(msg.ResponseBody["message"], Equals, `cannot find handler for message kind "unknown-kind"`)
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageApplyError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
			},
		}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			return "", &handlers.Error{
				Kind: client.ErrorKindAssertionNotFound,
				Err:  fmt.Errorf("cannot apply message: system in inconsistent state"),
			}
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ApplyChangeID, Equals, "")
	c.Check(msg.ResponseStatus, Equals, asserts.MessageStatusError)
	c.Check(msg.ResponseBody, DeepEquals, map[string]any{
		"kind":    "assertion-not-found",
		"message": "cannot apply message: system in inconsistent state",
	})
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageIdempotent(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	applyCalls := 0
	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			applyCalls++
			chg := st.NewChange("subsystem", "apply payload")
			handlers.MarkChangeForMessage(chg, msg)
			return chg.ID(), nil
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "msg1", "test-kind"),
				},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	for i := 1; i <= 3; i++ {
		t := s.st.NewTask("apply-mgmt-message", fmt.Sprintf("apply msg1 attempt %d", i))
		t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
		chg.AddTask(t)
	}

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Check(applyCalls, Equals, 1)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)
	msg := ms.Sequences["operator/msg1"].Messages[0]
	c.Check(msg.ApplyChangeID, Not(Equals), "")

	applyChg := s.st.Change(msg.ApplyChangeID)
	c.Assert(applyChg, Not(IsNil))
	key, ok := handlers.ChangeMessageKey(applyChg)
	c.Check(ok, Equals, true)
	c.Check(key, Equals, msg.Key())
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageRecoverExistingChange(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "msg1", "test-kind"),
				},
			},
		},
	}
	s.mgr.SetState(ms)

	// Simulate a change that was created and marked before the crash.
	existingChg := s.st.NewChange("subsystem", "apply payload")
	handlers.MarkChangeForMessage(existingChg, *ms.Sequences["operator/msg1"].Messages[0])

	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(context.Context, *state.State, handlers.RequestMessage) (string, error) {
			c.Error("apply must not be called when a marked change already exists")
			return "", nil
		},
	})

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("apply-mgmt-message", "apply msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoApplyMessage(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, IsNil)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.Sequences["operator/msg1"].Messages[0].ApplyChangeID, Equals, existingChg.ID())
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageSequenceNotFound(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences:      make(map[string]*devicemgmtstate.SequenceState),
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("apply-mgmt-message", "apply message with unknown base id")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/seqA-2")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoApplyMessage(t, &tomb.Tomb{})
	s.st.Lock()

	c.Assert(err, ErrorMatches, `cannot find sequence "operator/seqA"`)
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageMessageNotFound(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/seqA": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "seqA-1", "test-kind"),
				},
			},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("apply-mgmt-message", "apply missing sequenced message")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/seqA-2")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoApplyMessage(t, &tomb.Tomb{})
	s.st.Lock()

	c.Assert(err, ErrorMatches, `cannot find message "operator/seqA-2"`)
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageConcurrentWriteAfterApply(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "test-kind", "token-2"),
			},
		}, nil
	})

	firstCall := true
	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			if firstCall {
				firstCall = false
				// Wait for the other lane's full write before resuming.
				lane2Done := make(chan struct{})
				st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
					if t.Kind() == "apply-mgmt-message" && new == state.DoneStatus {
						close(lane2Done)
						return true
					}
					return false
				})

				st.Unlock()
				<-lane2Done
				st.Lock()
			}

			chg := st.NewChange("subsystem", "apply payload")
			handlers.MarkChangeForMessage(chg, msg)
			return chg.ID(), nil
		},
	})

	s.runner.AddHandler("queue-mgmt-response", noopTask, nil)

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	for i := 1; i <= 2; i++ {
		msgKey := fmt.Sprintf("operator/msg%d", i)
		applyChgID := ms.Sequences[msgKey].Messages[0].ApplyChangeID
		c.Check(applyChgID, Not(Equals), "")

		applyChg := s.st.Change(applyChgID)
		c.Assert(applyChg, Not(IsNil))
		_, ok := handlers.ChangeMessageKey(applyChg)
		c.Check(ok, Equals, true)
	}
}

func (s *deviceMgmtMgrSuite) TestDoApplyMessageRetriesOnContextCancellation(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	tb := &tomb.Tomb{}
	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(context.Context, *state.State, handlers.RequestMessage) (string, error) {
			// Kill the tomb mid-call to simulate a shutdown or abort racing
			// with this handler call.
			tb.Kill(fmt.Errorf("shutting down"))
			chg := s.st.NewChange("subsystem", "apply payload")
			return chg.ID(), nil
		},
	})

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{
					s.makeRequestMessage("operator", "msg1", "test-kind"),
				},
			},
		},
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("apply-mgmt-message", "apply msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoApplyMessage(t, tb)
	s.st.Lock()

	c.Assert(err, FitsTypeOf, &state.Retry{})
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSequencedOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "mesg-1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			c.Check(accountID, Equals, "operator")
			c.Check(messageID, Equals, "mesg-1")
			c.Check(status, Equals, asserts.MessageStatusSuccess)
			c.Check(string(body), Equals, `{"values":"ok"}`)

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	// The sequence entry is kept because Applied must be preserved.
	c.Check(ms.Sequences["operator/mesg"].Messages, HasLen, 0)
	c.Check(ms.Sequences["operator/mesg"].Applied, Equals, 1)

	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/mesg-1"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseUnsequencedOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "mesg", "test-kind", "token-1"),
			},
		}, nil
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	// Unsequenced messages have no Applied progress to carry forward.
	c.Check(ms.Sequences, HasLen, 0)

	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/mesg"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseStatusAlreadyKnown(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "mesg-1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.runner.AddHandler("validate-mgmt-message", func(t *state.Task, _ *tomb.Tomb) error {
		t.State().Lock()
		defer t.State().Unlock()

		ms, err := s.mgr.GetState()
		c.Assert(err, IsNil)

		ms.Sequences["operator/mesg"].Messages[0].ResponseStatus = asserts.MessageStatusRejected
		ms.Sequences["operator/mesg"].Messages[0].ResponseBody = map[string]any{
			"message": "device not in target list",
		}
		s.mgr.SetState(ms)

		return nil
	}, nil)

	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(context.Context, *state.State, handlers.RequestMessage) (string, error) {
			c.Error("apply must not be called when ResponseStatus is already set")
			return "", nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			// A message whose ResponseStatus was set earlier in the pipeline (e.g. by
			// rejectSequence) must be signed and queued without calling handler.ResultFromChange.
			c.Error("resultFromChange must not be called when ResponseStatus is already set")
			return nil, nil
		},
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			c.Check(messageID, Equals, "mesg-1")
			c.Check(status, Equals, asserts.MessageStatusRejected)
			c.Check(string(body), Equals, `{"message":"device not in target list"}`)

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences["operator/mesg"], IsNil)
	c.Check(ms.SequenceLRU, HasLen, 0)

	c.Assert(ms.ReadyResponses, HasLen, 1)
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseIdempotent(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	signCalls := 0
	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			signCalls++
			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	sentResponses := 0
	s.mockStore(func(_ context.Context, req *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		sentResponses += len(req.Messages)
		return &store.MessageExchangeResponse{}, nil
	})

	msg := s.makeRequestMessage("operator", "msg1", "test-kind")
	msg.ResponseStatus = asserts.MessageStatusSuccess
	msg.ResponseBody = map[string]any{"values": "ok"}

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{msg},
			},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	for i := 1; i <= 3; i++ {
		t := s.st.NewTask("queue-mgmt-response", fmt.Sprintf("queue msg1 attempt %d", i))
		t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
		chg.AddTask(t)
	}

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Check(signCalls, Equals, 1)
	c.Check(sentResponses, Equals, 1)
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseResultFromChangeError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "mesg-1", "test-kind", "token-1"),
			},
		}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			chg := s.newSubsystemChange(st, msg, func(t *state.Task) {
				t.SetStatus(state.DoneStatus)
			})
			return chg.ID(), nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			return nil, &handlers.Error{
				Kind: client.ErrorKindConfigNoSuchOption,
				Err:  fmt.Errorf("cannot get result from change: operation failed"),
			}
		},
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			c.Check(messageID, Equals, "mesg-1")
			c.Check(status, Equals, asserts.MessageStatusError)
			c.Check(string(body), Equals, `{"kind":"option-not-found","message":"cannot get result from change: operation failed"}`)

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences["operator/mesg"], IsNil)
	c.Check(ms.SequenceLRU, HasLen, 0)

	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/mesg-1"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSubsystemChangeNotFound(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	msg := s.makeRequestMessage("operator", "msg1", "test-kind")
	msg.ApplyChangeID = "16384"

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{msg},
			},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	handlers.Register("test-kind", &mockMessageHandler{
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			c.Error("resultFromChange must not be called when subsystem change cannot be found")
			return nil, nil
		},
	})

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("queue-mgmt-response", "queue response for msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoQueueResponse(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, ErrorMatches, `internal error: cannot find subsystem change "16384"`)
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSubsystemChangeError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	type test struct {
		name         string
		setTaskState func(t *state.Task)
		expectedBody string
	}

	tests := []test{
		{
			name: "error",
			setTaskState: func(t *state.Task) {
				t.SetStatus(state.ErrorStatus)
				t.Errorf("an error occurred")
			},
			expectedBody: `{"message":"cannot perform the following tasks:\n- subsystem task (an error occurred)"}`,
		},
		{
			name: "held",
			setTaskState: func(t *state.Task) {
				t.SetStatus(state.HoldStatus)
			},
			expectedBody: `{"message":"cannot process message: change is in unexpected status \"Hold\""}`,
		},
	}

	for i, tt := range tests {
		cmt := Commentf("%s test", tt.name)
		msgID := fmt.Sprintf("msg%d", i+1)

		s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
			return &store.MessageExchangeResponse{
				Messages: []store.MessageWithToken{
					s.makeStoreRequestMessage(c, "operator", msgID, "test-kind", fmt.Sprintf("token-%d", i+1)),
				},
			}, nil
		})

		handlers.Register("test-kind", &mockMessageHandler{
			apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
				chg := s.newSubsystemChange(st, msg, tt.setTaskState)
				return chg.ID(), nil
			},
			resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
				c.Error("resultFromChange must not be called when subsystem change did not finish with DoneStatus")
				return nil, nil
			},
		})

		s.mgr.MockBackend(&mockDeviceBackend{
			serial: s.deviceSerial,
			sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
				c.Check(messageID, Equals, msgID, cmt)
				c.Check(status, Equals, asserts.MessageStatusError, cmt)
				c.Check(string(body), Equals, tt.expectedBody, cmt)

				return s.makeResponseMessage(accountID, messageID, status, body)
			},
		})

		s.settle(c)

		ms, err := s.mgr.GetState()
		c.Assert(err, IsNil, cmt)

		c.Assert(ms.ReadyResponses, HasLen, 1, cmt)
		c.Check(ms.ReadyResponses["operator/"+msgID].Format, Equals, "assertion", cmt)

		devicemgmtstate.MockTimeNow(fixedTestTime.Add(time.Duration(i+1) * 2 * devicemgmtstate.DefaultExchangeInterval))
	}
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseNoHandlerForMessageKind(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	msg := s.makeRequestMessage("operator", "msg1", "unknown-kind")
	msg.Body = `what is this?`

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{msg},
			},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			c.Check(accountID, Equals, "operator")
			c.Check(messageID, Equals, "msg1")
			c.Check(status, Equals, asserts.MessageStatusError)
			c.Check(string(body), Equals, `{"message":"cannot find handler for message kind \"unknown-kind\""}`)

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("queue-mgmt-response", "queue response for msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoQueueResponse(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, IsNil)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences, HasLen, 0)

	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/msg1"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSubsystemChangeEventuallyReady(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	subsysChg := s.st.NewChange("subsys-op", "subsystem operation")
	subsysChg.SetStatus(state.DoingStatus)

	msg := s.makeRequestMessage("operator", "msg1", "test-kind")
	msg.ApplyChangeID = subsysChg.ID()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {
				Messages: []*handlers.RequestMessage{msg},
			},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	changeReady := false
	handlers.Register("test-kind", &mockMessageHandler{
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			if !changeReady {
				c.Error("resultFromChange must not be called while subsystem change is not ready")
			}

			return map[string]any{"values": "ok"}, nil
		},
	})

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("queue-mgmt-response", "queue response for msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoQueueResponse(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, FitsTypeOf, &state.Retry{})

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.ReadyResponses, HasLen, 0)

	// Now mark the subsystem change as done and verify the handler proceeds.
	changeReady = true
	subsysChg.SetStatus(state.DoneStatus)

	s.st.Unlock()
	err = s.mgr.DoQueueResponse(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, IsNil)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.ReadyResponses, HasLen, 1)
	c.Check(ms.ReadyResponses["operator/msg1"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSubsystemChangeNeverReady(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.AddCleanup(devicemgmtstate.MockTaskMaxRetryAttempts(2))

	msg := s.makeRequestMessage("operator", "msg1", "test-kind")

	subsysChg := s.st.NewChange("subsystem", "apply payload")
	handlers.MarkChangeForMessage(subsysChg, *msg)
	subsysTask := s.st.NewTask("subsys-task", "subsystem task")
	subsysChg.AddTask(subsysTask)
	subsysTask.SetStatus(state.DoingStatus) // never becomes ready
	msg.ApplyChangeID = subsysChg.ID()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {Messages: []*handlers.RequestMessage{msg}},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	handlers.Register("test-kind", &mockMessageHandler{
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			c.Error("resultFromChange must not be called while subsystem change is not ready")
			return nil, nil
		},
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			c.Check(status, Equals, asserts.MessageStatusError)
			c.Check(string(body), Equals, fmt.Sprintf(
				`{"message":"cannot process message: subsystem change \"%s\" did not complete after 2 attempts"}`,
				subsysChg.ID(),
			))
			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("queue-mgmt-response", "queue response for msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	// First two attempts stay within the (mocked) budget of 2 and retry.
	for i := 0; i < 2; i++ {
		s.st.Unlock()
		err := s.mgr.DoQueueResponse(t, &tomb.Tomb{})
		s.st.Lock()
		c.Assert(err, FitsTypeOf, &state.Retry{})
	}

	// The third attempt exceeds the budget and persists a final error response.
	s.st.Unlock()
	err := s.mgr.DoQueueResponse(t, &tomb.Tomb{})
	s.st.Lock()
	c.Assert(err, IsNil)

	ms, err = s.mgr.GetState()
	c.Assert(err, IsNil)
	c.Check(ms.Sequences, HasLen, 0)
	c.Assert(ms.ReadyResponses, HasLen, 1)
	c.Check(subsysTask.Status(), Equals, state.AbortStatus)
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseSigningError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "mesg-1", "test-kind", "token-1"),
			},
		}, nil
	})

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(_, _ string, _ asserts.MessageStatus, _ []byte) (*asserts.ResponseMessage, error) {
			return nil, fmt.Errorf("device key not found")
		},
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	ti := buildTaskIndex(c, changes[0])

	queueTask := ti.queue["operator/mesg-1"]
	c.Assert(queueTask, NotNil)
	c.Check(queueTask.Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(queueTask.Log(), "\n"), testutil.Contains, "cannot sign response message: device key not found")

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(ms.Sequences["operator/mesg"].Applied, Equals, 0)
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseConcurrentWriteAfterResultFromChange(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "msg1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "msg2", "test-kind", "token-2"),
			},
		}, nil
	})

	firstCall := true
	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			chg := s.newSubsystemChange(st, msg, func(t *state.Task) {
				t.SetStatus(state.DoneStatus)
			})
			return chg.ID(), nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			if firstCall {
				firstCall = false
				// Wait for the other lane's full write before resuming.
				lane2Done := make(chan struct{})
				s.st.AddTaskStatusChangedHandler(func(t *state.Task, _, new state.Status) (remove bool) {
					if t.Kind() == "queue-mgmt-response" && new == state.DoneStatus {
						close(lane2Done)
						return true
					}
					return false
				})

				s.st.Unlock()
				<-lane2Done
				s.st.Lock()
			}

			return map[string]any{"values": "ok"}, nil
		},
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Assert(ms.ReadyResponses, HasLen, 2)
	c.Check(ms.ReadyResponses["operator/msg1"].Format, Equals, "assertion")
	c.Check(ms.ReadyResponses["operator/msg2"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseRejectedSequenceEvicted(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "seqA-1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "operator", "seqA-2", "test-kind", "token-2"),
				s.makeStoreRequestMessage(c, "operator", "seqA-3", "test-kind", "token-3"),
				s.makeStoreRequestMessage(c, "operator", "seqA-4", "test-kind", "token-4"),
			},
		}, nil
	})

	handlers.Register("test-kind", &mockMessageHandler{
		validate: func(_ context.Context, _ *state.State, msg handlers.RequestMessage) error {
			// The second message is rejected mid-pipeline.
			if msg.SeqNum == 2 {
				return fmt.Errorf("cannot validate message")
			}

			return nil
		},
		apply: func(_ context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			chg := s.newSubsystemChange(st, msg, func(t *state.Task) {
				t.SetStatus(state.DoneStatus)
			})
			return chg.ID(), nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			return map[string]any{"values": "ok"}, nil
		},
	})

	signed := make(map[string]asserts.MessageStatus)
	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		sign: func(accountID, messageID string, status asserts.MessageStatus, body []byte) (*asserts.ResponseMessage, error) {
			signed[messageID] = status

			return s.makeResponseMessage(accountID, messageID, status, body)
		},
	})

	s.settle(c)

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	c.Check(signed, DeepEquals, map[string]asserts.MessageStatus{
		"seqA-1": asserts.MessageStatusSuccess,
		"seqA-2": asserts.MessageStatusRejected,
	})
	c.Assert(ms.ReadyResponses, HasLen, 2)
	c.Check(ms.ReadyResponses["operator/seqA-1"].Format, Equals, "assertion")
	c.Check(ms.ReadyResponses["operator/seqA-2"].Format, Equals, "assertion")

	// The rejection evicts the sequence.
	c.Check(ms.Sequences["operator/seqA"], IsNil)
	c.Check(ms.SequenceLRU, HasLen, 0)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Status(), Equals, state.DoneStatus)

	// Messages 3 & 4 aren't processed.
	ti := buildTaskIndex(c, changes[0])
	for _, key := range []string{"operator/seqA-3", "operator/seqA-4"} {
		cmt := Commentf("tasks for %s should be held", key)
		c.Check(ti.validate[key].Status(), Equals, state.HoldStatus, cmt)
		c.Check(ti.apply[key].Status(), Equals, state.HoldStatus, cmt)
		c.Check(ti.queue[key].Status(), Equals, state.HoldStatus, cmt)
	}
}

func (s *deviceMgmtMgrSuite) TestDoQueueResponseRetriesOnContextCancellation(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	tb := &tomb.Tomb{}
	msg := s.makeRequestMessage("operator", "msg1", "test-kind")

	handlers.Register("test-kind", &mockMessageHandler{
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			// Kill the tomb mid-call to simulate a shutdown or abort racing
			// with this handler call.
			tb.Kill(fmt.Errorf("shutting down"))
			return map[string]any{"ok": true}, nil
		},
	})

	subsysChg := s.newSubsystemChange(s.st, *msg, func(t *state.Task) {
		t.SetStatus(state.DoneStatus)
	})
	msg.ApplyChangeID = subsysChg.ID()

	ms := &devicemgmtstate.DeviceMgmtState{
		Sequences: map[string]*devicemgmtstate.SequenceState{
			"operator/msg1": {Messages: []*handlers.RequestMessage{msg}},
		},
		ReadyResponses: make(map[string]store.Message),
	}
	s.mgr.SetState(ms)

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("queue-mgmt-response", "queue response for msg1")
	t.Set(devicemgmtstate.TaskMessageKey, "operator/msg1")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoQueueResponse(t, tb)
	s.st.Lock()

	c.Assert(err, FitsTypeOf, &state.Retry{})
}

func (s *deviceMgmtMgrSuite) TestMessagesWithSameIDFromDifferentAccounts(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	// Two different accounts independently pick the same sequenced message ID.
	s.mockStore(func(_ context.Context, _ *store.MessageExchangeRequest) (*store.MessageExchangeResponse, error) {
		return &store.MessageExchangeResponse{
			Messages: []store.MessageWithToken{
				s.makeStoreRequestMessage(c, "operator", "seqA-1", "test-kind", "token-1"),
				s.makeStoreRequestMessage(c, "other-operator", "seqA-1", "test-kind", "token-2"),
			},
		}, nil
	})

	applied := make(map[string]int)
	handlers.Register("test-kind", &mockMessageHandler{
		apply: func(ctx context.Context, st *state.State, msg handlers.RequestMessage) (string, error) {
			applied[msg.Key()]++
			chg := s.newSubsystemChange(st, msg, func(t *state.Task) {
				t.SetStatus(state.DoneStatus)
			})
			return chg.ID(), nil
		},
		resultFromChange: func(context.Context, *state.Change) (map[string]any, error) {
			return map[string]any{"values": "ok"}, nil
		},
	})

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "device-management-exchange")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Status(), Equals, state.DoneStatus)

	// Both accounts' messages are applied independently.
	c.Check(applied, DeepEquals, map[string]int{
		"operator/seqA-1":       1,
		"other-operator/seqA-1": 1,
	})

	ms, err := s.mgr.GetState()
	c.Assert(err, IsNil)

	// Both accounts' sequences advance independently.
	c.Check(ms.Sequences["operator/seqA"].Applied, Equals, 1)
	c.Check(ms.Sequences["other-operator/seqA"].Applied, Equals, 1)

	// Both accounts have a complete, independent task chain.
	ti := buildTaskIndex(c, changes[0])
	assertMessagesDispatched(c, ti, []string{"operator/seqA-1", "other-operator/seqA-1"}, "cross-account")

	// Both accounts' responses are queued for the next exchange under their own key.
	c.Assert(ms.ReadyResponses, HasLen, 2)
	c.Check(ms.ReadyResponses["operator/seqA-1"].Format, Equals, "assertion")
	c.Check(ms.ReadyResponses["other-operator/seqA-1"].Format, Equals, "assertion")
}

func (s *deviceMgmtMgrSuite) TestParseRequestMessageInvalid(c *C) {
	type test struct {
		name        string
		message     store.Message
		expectedErr string
	}

	tests := []test{
		{
			name: "unsupported format",
			message: store.Message{
				Format: "json",
				Data:   `{"some": "data"}`,
			},
			expectedErr: `cannot process assertion: unsupported format "json"`,
		},
		{
			name: "invalid assertion data",
			message: store.Message{
				Format: "assertion",
				Data:   "not-an-assertion",
			},
			expectedErr: `cannot decode assertion: assertion content/signature separator not found`,
		},
		{
			name: "wrong assertion type",
			message: store.Message{
				Format: "assertion",
				Data:   string(asserts.Encode(s.storeStack.TrustedKey)),
			},
			expectedErr: `cannot process assertion: expected "request-message" but got \"account-key\"`,
		},
	}

	for _, tt := range tests {
		cmt := Commentf("%s test", tt.name)

		msg, err := devicemgmtstate.ParseRequestMessage(tt.message)
		c.Check(err, ErrorMatches, tt.expectedErr, cmt)
		c.Check(msg, IsNil, cmt)
	}
}

func (s *deviceMgmtMgrSuite) TestFindChangeByMgmtMessageKey(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	msg := handlers.RequestMessage{AccountID: "operator", BaseID: "msg1"}

	chg := s.st.NewChange("subsystem", "apply payload")
	handlers.MarkChangeForMessage(chg, msg)

	found := devicemgmtstate.FindChangeByMgmtMessageKey(s.st, "operator/msg1")
	c.Assert(found, NotNil)
	c.Check(found.ID(), Equals, chg.ID())

	notFound := devicemgmtstate.FindChangeByMgmtMessageKey(s.st, "operator/other-msg")
	c.Check(notFound, IsNil)
}

func queueUploadConfdbControl(st *state.State) *state.Change {
	chg := st.NewChange("upload-confdb-control", "Upload confdb-control assertion to the Store")
	chg.AddTask(st.NewTask("upload-confdb-control", "Upload confdb-control assertion"))
	return chg
}

func (s *deviceMgmtMgrSuite) TestUpdateConfdbControlOK(c *C) {
	tcs := []struct {
		action  devicemgmtstate.ConfdbControlAction
		summary string
	}{
		{
			action: devicemgmtstate.ConfdbControlAction{
				Action:          "delegate",
				OperatorID:      "jane",
				Authentications: []string{"store"},
				Views:           []string{"account/confdb/view"},
			},
			summary: `Delegate confdb views to "jane"`,
		},
		{
			action: devicemgmtstate.ConfdbControlAction{
				Action:     "undelegate",
				OperatorID: "jane",
			},
			summary: `Undelegate confdb views from "jane"`,
		},
	}

	for _, tc := range tcs {
		st := state.New(nil)
		st.Lock()

		chg, err := devicemgmtstate.UpdateConfdbControl(st, tc.action)
		c.Assert(err, IsNil)
		c.Assert(chg, NotNil)
		c.Check(chg.Kind(), Equals, "update-confdb-control")
		c.Check(chg.Summary(), Equals, tc.summary)

		tasks := chg.Tasks()
		c.Assert(tasks, HasLen, 2)
		c.Check(tasks[0].Kind(), Equals, "update-confdb-control")
		c.Check(tasks[0].Status(), Equals, state.DoStatus)
		var got devicemgmtstate.ConfdbControlAction
		c.Assert(tasks[0].Get("confdb-control-action", &got), IsNil)
		c.Check(got, DeepEquals, tc.action)

		c.Check(tasks[1].Kind(), Equals, "upload-confdb-control")
		c.Check(tasks[1].Status(), Equals, state.DoStatus)
		c.Check(tasks[1].WaitTasks(), DeepEquals, []*state.Task{tasks[0]})

		st.Unlock()
	}
}

func (s *deviceMgmtMgrSuite) TestUpdateConfdbControlUnknownAction(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	chg, err := devicemgmtstate.UpdateConfdbControl(st, devicemgmtstate.ConfdbControlAction{
		Action:     "invalid",
		OperatorID: "jane",
	})
	c.Check(err, ErrorMatches, `unknown action "invalid"`)
	c.Check(chg, IsNil)
	c.Check(st.Changes(), HasLen, 0)
}

func (s *deviceMgmtMgrSuite) TestUpdateConfdbControlConflict(c *C) {
	tcs := []struct {
		name         string
		changeKind   string
		updateStatus state.Status
		uploadStatus state.Status
		expectErr    bool
	}{
		{
			name:         "update task waiting",
			changeKind:   "update-confdb-control",
			updateStatus: state.DoStatus,
			uploadStatus: state.DoStatus,
			expectErr:    true,
		},
		{
			name:         "update task running",
			changeKind:   "update-confdb-control",
			updateStatus: state.DoingStatus,
			uploadStatus: state.DoStatus,
			expectErr:    true,
		},
		{
			name:         "update done upload running",
			changeKind:   "update-confdb-control",
			updateStatus: state.DoneStatus,
			uploadStatus: state.DoingStatus,
			expectErr:    false,
		},
		{
			name:         "previous change done",
			changeKind:   "update-confdb-control",
			updateStatus: state.DoneStatus,
			uploadStatus: state.DoneStatus,
			expectErr:    false,
		},
		{
			name:         "other change kind waiting",
			changeKind:   "device-management-exchange",
			updateStatus: state.DoStatus,
			uploadStatus: state.DoStatus,
			expectErr:    false,
		},
	}

	action := devicemgmtstate.ConfdbControlAction{
		Action:          "delegate",
		OperatorID:      "jane",
		Authentications: []string{"store"},
		Views:           []string{"account/confdb/view"},
	}

	for _, tc := range tcs {
		st := state.New(nil)
		st.Lock()

		existing := st.NewChange(tc.changeKind, "existing change")
		updateTask := st.NewTask("update-confdb-control", "update")
		existing.AddTask(updateTask)
		uploadTask := st.NewTask("upload-confdb-control", "upload")
		existing.AddTask(uploadTask)
		updateTask.SetStatus(tc.updateStatus)
		uploadTask.SetStatus(tc.uploadStatus)

		chg, err := devicemgmtstate.UpdateConfdbControl(st, action)
		if tc.expectErr {
			c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{}, Commentf("%s", tc.name))
			c.Check(err, ErrorMatches, "confdb-control assertion update already in progress", Commentf("%s", tc.name))
			c.Check(chg, IsNil, Commentf("%s", tc.name))
			c.Check(st.Changes(), HasLen, 1, Commentf("%s", tc.name))
		} else {
			c.Assert(err, IsNil, Commentf("%s", tc.name))
			c.Assert(chg, NotNil, Commentf("%s", tc.name))
			c.Check(chg.ID(), Not(Equals), existing.ID(), Commentf("%s", tc.name))
			c.Check(st.Changes(), HasLen, 2, Commentf("%s", tc.name))
		}

		st.Unlock()
	}
}

func (s *deviceMgmtMgrSuite) TestDoUpdateConfdbControlOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	c.Assert(assertstate.Add(s.st, s.serial), IsNil)
	s.mgr.MockBackend(&mockDeviceBackend{
		serial:            s.deviceSerial,
		confdbControl:     s.confdbControlFromDB,
		signConfdbControl: s.signConfdbControl,
		sign:              s.makeResponseMessage,
	})

	var uploaded []*asserts.ConfdbControl
	s.store.uploadConfdbControl = func(_ context.Context, cc *asserts.ConfdbControl, serial *asserts.Serial) error {
		uploaded = append(uploaded, cc)
		c.Check(serial, Equals, s.serial)
		return nil
	}

	// Initial delegation creates revision 0 and uploads it.
	chg1, err := devicemgmtstate.UpdateConfdbControl(s.st, devicemgmtstate.ConfdbControlAction{
		Action:          "delegate",
		OperatorID:      "jane",
		Authentications: []string{"store"},
		Views:           []string{"account/confdb/view"},
	})
	c.Assert(err, IsNil)
	s.settle(c)
	c.Check(chg1.Status(), Equals, state.DoneStatus)

	cc, err := s.confdbControlFromDB()
	c.Assert(err, IsNil)
	c.Check(cc.Revision(), Equals, 0)
	ctrl := cc.Control()
	c.Check(ctrl.Groups(), DeepEquals, []any{
		map[string]any{
			"operators":       []any{"jane"},
			"authentications": []any{"store"},
			"views":           []any{"account/confdb/view"},
		},
	})
	c.Assert(uploaded, HasLen, 1)
	c.Check(uploaded[0].Revision(), Equals, 0)

	// Follow-up undelegation creates revision 1 and uploads it.
	chg2, err := devicemgmtstate.UpdateConfdbControl(s.st, devicemgmtstate.ConfdbControlAction{
		Action:          "undelegate",
		OperatorID:      "jane",
		Authentications: []string{"store"},
	})
	c.Assert(err, IsNil)
	s.settle(c)
	c.Check(chg2.Status(), Equals, state.DoneStatus)

	cc, err = s.confdbControlFromDB()
	c.Assert(err, IsNil)
	c.Check(cc.Revision(), Equals, 1)
	ctrl = cc.Control()
	c.Check(ctrl.Groups(), HasLen, 0)
	c.Assert(uploaded, HasLen, 2)
	c.Check(uploaded[1].Revision(), Equals, 1)
}

func (s *deviceMgmtMgrSuite) TestDoUpdateConfdbControlNoSerial(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:            func() (*asserts.Serial, error) { return nil, state.ErrNoState },
		signConfdbControl: s.signConfdbControl,
		sign:              s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		c.Error("unexpected upload after update failure")
		return nil
	}

	chg, err := devicemgmtstate.UpdateConfdbControl(s.st, devicemgmtstate.ConfdbControlAction{
		Action:          "delegate",
		OperatorID:      "jane",
		Authentications: []string{"store"},
		Views:           []string{"account/confdb/view"},
	})
	c.Assert(err, IsNil)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	tasks := chg.Tasks()
	c.Assert(tasks, HasLen, 2)
	c.Check(tasks[0].Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(tasks[0].Log(), "\n"), testutil.Contains, "device has no identity yet")
	c.Check(tasks[1].Status(), Equals, state.HoldStatus)
}

func (s *deviceMgmtMgrSuite) TestDoUpdateConfdbControlErrors(c *C) {
	tcs := []struct {
		name    string
		backend *mockDeviceBackend
		errMsg  string
	}{
		{
			name: "serial error",
			backend: &mockDeviceBackend{
				serial: func() (*asserts.Serial, error) { return nil, fmt.Errorf("serial lookup failed") },
			},
			errMsg: "serial lookup failed",
		},
		{
			name: "database error",
			backend: &mockDeviceBackend{
				serial:        s.deviceSerial,
				confdbControl: func() (*asserts.ConfdbControl, error) { return nil, fmt.Errorf("database unavailable") },
			},
			errMsg: "database unavailable",
		},
		{
			name: "signing error",
			backend: &mockDeviceBackend{
				serial: s.deviceSerial,
			},
			errMsg: "cannot sign confdb-control without device key",
		},
		{
			name: "ack error",
			backend: &mockDeviceBackend{
				serial: s.deviceSerial,
				signConfdbControl: func(groups []any, revision int) (*asserts.ConfdbControl, error) {
					return assertstest.FakeAssertion(map[string]any{
						"type":     "confdb-control",
						"brand-id": s.serial.BrandID(),
						"model":    s.serial.Model(),
						"serial":   s.serial.Serial(),
						"groups":   groups,
					}).(*asserts.ConfdbControl), nil
				},
			},
			errMsg: `cannot check no-authority assertion type "confdb-control": confdb-control's signing key doesn't match the device key`,
		},
	}

	s.st.Lock()
	defer s.st.Unlock()

	c.Assert(assertstate.Add(s.st, s.serial), IsNil)

	for _, tc := range tcs {
		s.mgr.MockBackend(tc.backend)
		s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
			c.Errorf("%s: unexpected upload after update failure", tc.name)
			return nil
		}

		chg, err := devicemgmtstate.UpdateConfdbControl(s.st, devicemgmtstate.ConfdbControlAction{
			Action:          "delegate",
			OperatorID:      "jane",
			Authentications: []string{"store"},
			Views:           []string{"account/confdb/view"},
		})
		c.Assert(err, IsNil)

		s.settle(c)

		c.Check(chg.Status(), Equals, state.ErrorStatus, Commentf("%s", tc.name))
		tasks := chg.Tasks()
		c.Assert(tasks, HasLen, 2, Commentf("%s", tc.name))
		c.Check(tasks[0].Status(), Equals, state.ErrorStatus, Commentf("%s", tc.name))
		c.Check(strings.Join(tasks[0].Log(), "\n"), testutil.Contains, tc.errMsg, Commentf("%s", tc.name))
		c.Check(tasks[1].Status(), Equals, state.HoldStatus, Commentf("%s", tc.name))
	}
}

func (s *deviceMgmtMgrSuite) TestDoUpdateConfdbControlUploadErrorKeepsAssertion(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	c.Assert(assertstate.Add(s.st, s.serial), IsNil)
	s.mgr.MockBackend(&mockDeviceBackend{
		serial:            s.deviceSerial,
		confdbControl:     s.confdbControlFromDB,
		signConfdbControl: s.signConfdbControl,
		sign:              s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		return fmt.Errorf("store unavailable")
	}

	chg, err := devicemgmtstate.UpdateConfdbControl(s.st, devicemgmtstate.ConfdbControlAction{
		Action:          "delegate",
		OperatorID:      "jane",
		Authentications: []string{"store"},
		Views:           []string{"account/confdb/view"},
	})
	c.Assert(err, IsNil)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	tasks := chg.Tasks()
	c.Assert(tasks, HasLen, 2)
	c.Check(tasks[0].Status(), Equals, state.DoneStatus)
	c.Check(tasks[1].Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(tasks[1].Log(), "\n"), testutil.Contains, "store unavailable")

	// The local assertion remains committed even when the upload fails.
	cc, err := s.confdbControlFromDB()
	c.Assert(err, IsNil)
	c.Check(cc.Revision(), Equals, 0)
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlOK(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:        s.deviceSerial,
		confdbControl: s.deviceConfdbControl,
		sign:          s.makeResponseMessage,
	})

	calls := 0
	s.store.uploadConfdbControl = func(_ context.Context, uploaded *asserts.ConfdbControl, uploadedSerial *asserts.Serial) error {
		// The handler must not hold the state lock during the upload.
		s.st.Lock()
		defer s.st.Unlock()

		calls++
		c.Check(uploaded, Equals, s.confdbControl)
		c.Check(uploadedSerial, Equals, s.serial)
		return nil
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	c.Check(calls, Equals, 1)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Status(), Equals, state.DoneStatus)
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlNoConfdbControl(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		c.Error("unexpected upload without a confdb-control assertion")
		return nil
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Status(), Equals, state.DoneStatus)
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlNoSerial(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:        func() (*asserts.Serial, error) { return nil, state.ErrNoState },
		confdbControl: s.deviceConfdbControl,
		sign:          s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		c.Error("unexpected upload without a serial")
		return nil
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	c.Check(changes[0].Status(), Equals, state.DoneStatus)
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlSerialError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:        func() (*asserts.Serial, error) { return nil, fmt.Errorf("database unavailable") },
		confdbControl: s.deviceConfdbControl,
		sign:          s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		c.Error("unexpected upload after a serial lookup error")
		return nil
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	tasks := changes[0].Tasks()
	c.Assert(tasks, HasLen, 1)
	c.Check(tasks[0].Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(tasks[0].Log(), "\n"), testutil.Contains, "database unavailable")
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlDatabaseError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial: s.deviceSerial,
		confdbControl: func() (*asserts.ConfdbControl, error) {
			return nil, fmt.Errorf("database unavailable")
		},
		sign: s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		c.Error("unexpected upload after a database error")
		return nil
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	tasks := changes[0].Tasks()
	c.Assert(tasks, HasLen, 1)
	c.Check(tasks[0].Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(tasks[0].Log(), "\n"), testutil.Contains, "database unavailable")
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlStoreError(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:        s.deviceSerial,
		confdbControl: s.deviceConfdbControl,
		sign:          s.makeResponseMessage,
	})

	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		return fmt.Errorf("store unavailable")
	}

	queueUploadConfdbControl(s.st)

	s.settle(c)

	changes := changesOfKind(s.st.Changes(), "upload-confdb-control")
	c.Assert(changes, HasLen, 1)
	tasks := changes[0].Tasks()
	c.Assert(tasks, HasLen, 1)
	c.Check(tasks[0].Status(), Equals, state.ErrorStatus)
	c.Check(strings.Join(tasks[0].Log(), "\n"), testutil.Contains, "store unavailable")
}

func (s *deviceMgmtMgrSuite) TestDoUploadConfdbControlRetriesOnContextCancellation(c *C) {
	s.st.Lock()
	defer s.st.Unlock()

	s.mgr.MockBackend(&mockDeviceBackend{
		serial:        s.deviceSerial,
		confdbControl: s.deviceConfdbControl,
		sign:          s.makeResponseMessage,
	})

	tb := &tomb.Tomb{}
	s.store.uploadConfdbControl = func(context.Context, *asserts.ConfdbControl, *asserts.Serial) error {
		// Kill the tomb mid-call to simulate a shutdown racing with the upload.
		tb.Kill(fmt.Errorf("shutting down"))
		return context.Canceled
	}

	chg := s.st.NewChange("test", "test change")
	t := s.st.NewTask("upload-confdb-control", "upload confdb-control")
	chg.AddTask(t)

	s.st.Unlock()
	err := s.mgr.DoUploadConfdbControl(t, tb)
	s.st.Lock()

	c.Assert(err, FitsTypeOf, &state.Retry{})
}

func (s *deviceMgmtMgrSuite) TestUploadConfdbControlBlocked(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	upload1 := st.NewTask("upload-confdb-control", "upload 1")
	upload2 := st.NewTask("upload-confdb-control", "upload 2")
	other := st.NewTask("update-confdb-control", "update")

	c.Check(devicemgmtstate.UploadConfdbControlBlocked(other, []*state.Task{upload1}), Equals, false)
	c.Check(devicemgmtstate.UploadConfdbControlBlocked(upload2, nil), Equals, false)
	c.Check(devicemgmtstate.UploadConfdbControlBlocked(upload2, []*state.Task{other}), Equals, false)
	c.Check(devicemgmtstate.UploadConfdbControlBlocked(upload2, []*state.Task{other, upload1}), Equals, true)
}

func changesOfKind(changes []*state.Change, kind string) []*state.Change {
	var result []*state.Change
	for _, chg := range changes {
		if chg.Kind() == kind {
			result = append(result, chg)
		}
	}

	sort.Slice(result, func(i, j int) bool {
		idI, _ := strconv.Atoi(result[i].ID())
		idJ, _ := strconv.Atoi(result[j].ID())
		return idI < idJ
	})

	return result
}

type taskIndex struct {
	validate map[string]*state.Task
	apply    map[string]*state.Task
	queue    map[string]*state.Task
}

// buildTaskIndex indexes message tasks by kind and message key, rejecting duplicates.
func buildTaskIndex(c *C, chg *state.Change) *taskIndex {
	ti := &taskIndex{
		validate: make(map[string]*state.Task),
		apply:    make(map[string]*state.Task),
		queue:    make(map[string]*state.Task),
	}
	for _, t := range chg.Tasks() {
		var key string
		err := t.Get(devicemgmtstate.TaskMessageKey, &key)
		if err != nil {
			continue
		}

		switch t.Kind() {
		case "validate-mgmt-message":
			c.Assert(ti.validate[key], IsNil, Commentf("duplicate validate-mgmt-message task for message %q", key))
			ti.validate[key] = t
		case "apply-mgmt-message":
			c.Assert(ti.apply[key], IsNil, Commentf("duplicate apply-mgmt-message task for message %q", key))
			ti.apply[key] = t
		case "queue-mgmt-response":
			c.Assert(ti.queue[key], IsNil, Commentf("duplicate queue-mgmt-response task for message %q", key))
			ti.queue[key] = t
		}
	}

	return ti
}

// assertMessagesDispatched checks that each message in msgKeys has a full
// validate/apply/queue task chain in ti.
func assertMessagesDispatched(c *C, ti *taskIndex, msgKeys []string, testName string) {
	for _, key := range msgKeys {
		cmt := Commentf("%s: expected %s to be dispatched", testName, key)
		c.Assert(ti.validate[key], NotNil, cmt)
		c.Assert(ti.apply[key], NotNil, cmt)
		c.Assert(ti.queue[key], NotNil, cmt)
	}
}

// assertMessagesNotDispatched checks that no message in msgKeys has any
// validate, apply, or queue task in ti.
func assertMessagesNotDispatched(c *C, ti *taskIndex, msgKeys []string, testName string) {
	for _, key := range msgKeys {
		cmt := Commentf("%s: expected %s to not be dispatched", testName, key)
		c.Assert(ti.validate[key], IsNil, cmt)
		c.Assert(ti.apply[key], IsNil, cmt)
		c.Assert(ti.queue[key], IsNil, cmt)
	}
}

// assertMessagesWaitOn checks that each message's validate task waits either
// on the dispatch task or on the preceding message's queue task.
func assertMessagesWaitOn(c *C, ti *taskIndex, waitOn map[string]string, testName string) {
	for msgKey, prevKey := range waitOn {
		cmt := Commentf("%s: invalid wait chain for %s", testName, msgKey)

		validate := ti.validate[msgKey]
		c.Assert(validate, NotNil, cmt)

		waitTasks := validate.WaitTasks()
		c.Assert(waitTasks, HasLen, 1, cmt)

		if prevKey == "<dispatch>" {
			c.Assert(waitTasks[0].Kind(), Equals, "dispatch-mgmt-messages", cmt)
		} else {
			prevQueue := ti.queue[prevKey]
			c.Assert(prevQueue, NotNil, cmt)
			c.Assert(waitTasks[0].ID(), Equals, prevQueue.ID(), cmt)
		}
	}
}
