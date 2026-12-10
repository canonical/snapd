// -*- Mode: Go; indent-tabs-mode: t -*-
/*
 * Copyright (C) 2024-2026 Canonical Ltd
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

package confdbstate

import (
	"context"
	"time"

	"github.com/snapcore/snapd/confdb"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/testutil"
)

var (
	ReadDatabag             = readDatabag
	WriteDatabag            = writeDatabag
	GetPlugsAffectedByPaths = getPlugsAffectedByPaths
	CreateChangeConfdbTasks = createChangeConfdbTasks
	CreateLoadConfdbTasks   = createLoadConfdbTasks
	SetWriteTransaction     = setWriteTransaction
	AddReadTransaction      = addReadTransaction
	UnsetOngoingTransaction = unsetOngoingTransaction
	SetViaView              = setViaView
)

type (
	ConfdbTransactions = confdbTransactions
	Access             = access
	AccessType         = accessType

	ConfdbMessageHandler = confdbMessageHandler
	DeviceBackend        = deviceBackend
)

func ChangeViewHandlerGenerator(ctx *hookstate.Context) hookstate.Handler {
	return &changeViewHandler{ctx: ctx}
}

func SaveViewHandlerGenerator(ctx *hookstate.Context) hookstate.Handler {
	return &saveViewHandler{ctx: ctx}
}

func MockReadDatabag(f func(st *state.State, account, confdbName string) (confdb.JSONDatabag, error)) func() {
	return testutil.Mock(&readDatabag, f)
}

func MockWriteDatabag(f func(st *state.State, databag confdb.JSONDatabag, account, confdbName string) error) func() {
	return testutil.Mock(&writeDatabag, f)
}

func MockEnsureNow(f func(*state.State)) func() {
	return testutil.Mock(&ensureNow, f)
}

func MockTransactionTimeout(dur time.Duration) func() {
	return testutil.Mock(&transactionTimeout, dur)
}

func MockDefaultWaitTimeout(dur time.Duration) func() {
	return testutil.Mock(&defaultWaitTimeout, dur)
}

func MockMaxDatabagSize(size int) func() {
	return testutil.Mock(&maxDatabagSize, size)
}

func SetBlockingSignal(key string, signalChan chan struct{}) {
	if blockingSignals == nil {
		blockingSignals = make(map[string]chan struct{})
	}
	blockingSignals[key] = signalChan
}

func ResetBlockingSignals() {
	blockingSignals = nil
}

func MaybeUnblockAccesses(txs *confdbTransactions) {
	maybeUnblockAccesses(txs)
}

func GetOngoingTxs(st *state.State, account, schemaName string) (ongoingTxs *confdbTransactions, updateTxStateFunc func(*confdbTransactions), err error) {
	return getOngoingTxs(st, account, schemaName)
}

func MockFetchConfdbSchemaAssertion(f func(*state.State, int, string, string) error) func() {
	return testutil.Mock(&AssertstateFetchConfdbSchemaAssertion, f)
}

func MockConfdbstateGetView(f func(*state.State, string, string, string) (*confdb.View, error)) func() {
	return testutil.Mock(&confdbstateGetView, f)
}

func MockConfdbstateReadConfdb(f func(context.Context, *state.State, *confdb.View, []string, map[string]any, confdb.Access) (string, error)) func() {
	return testutil.Mock(&confdbstateReadConfdb, f)
}

func MockConfdbstateWriteConfdb(f func(context.Context, *state.State, *confdb.View, map[string]any) (string, error)) func() {
	return testutil.Mock(&confdbstateWriteConfdb, f)
}

func NewConfdbMessageHandler(device DeviceBackend) *ConfdbMessageHandler {
	return &confdbMessageHandler{device: device}
}
