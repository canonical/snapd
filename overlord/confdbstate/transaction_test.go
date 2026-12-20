// -*- Mode: Go; indent-tabs-mode: t -*-
/*
 * Copyright (C) 2023-2024 Canonical Ltd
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

package confdbstate_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/confdb"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/overlord/confdbstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/testutil"
)

type transactionTestSuite struct {
	testutil.BaseTest

	state *state.State

	readCalled  int
	writeCalled int
}

func (s *transactionTestSuite) SetUpTest(c *C) {
	dirs.SetRootDir(c.MkDir())

	s.state = state.New(nil)
	s.state.Lock()
	s.AddCleanup(func() { s.state.Unlock() })

	s.readCalled = 0
	s.writeCalled = 0

	restore := confdbstate.MockReadDatabag(func(st *state.State, account, confdbName string) (confdb.JSONDatabag, error) {
		s.readCalled++
		return confdbstate.ReadDatabag(st, account, confdbName)
	})
	s.AddCleanup(restore)

	restore = confdbstate.MockWriteDatabag(func(st *state.State, bag confdb.JSONDatabag, account, confdbName string) error {
		s.writeCalled++
		return confdbstate.WriteDatabag(st, bag, account, confdbName)
	})
	s.AddCleanup(restore)
}

var _ = Suite(&transactionTestSuite{})

func (s *transactionTestSuite) TestSet(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	c.Assert(s.readCalled, Equals, 1)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)
	c.Assert(s.writeCalled, Equals, 0)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	_, err = bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *transactionTestSuite) TestRestoreCheckpoint(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	tx.Checkpoint()
	c.Assert(tx.Set(parsePath(c, "foo"), "original"), IsNil)
	tx.Checkpoint()

	c.Assert(tx.Set(parsePath(c, "foo"), "changed"), IsNil)
	c.Assert(tx.Set(parsePath(c, "temporary.child"), "value"), IsNil)
	c.Assert(tx.Unset(parsePath(c, "temporary.child")), IsNil)
	c.Assert(tx.PruneEmpty(), IsNil)
	c.Assert(txData(c, tx), Equals, `{"foo":"changed"}`)

	tx.Restore()
	c.Assert(txData(c, tx), Equals, `{"foo":"original"}`)
	c.Assert(tx.Set(parsePath(c, "bar"), "later"), IsNil)
	c.Assert(tx.Commit(s.state, confdb.NewJSONSchema()), IsNil)
	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	data, err := bag.Data()
	c.Assert(err, IsNil)
	c.Assert(string(data), Equals, `{"bar":"later","foo":"original"}`)
}

func (s *transactionTestSuite) TestCommit(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	c.Assert(s.readCalled, Equals, 1)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)
	c.Assert(s.readCalled, Equals, 1)
	c.Assert(s.writeCalled, Equals, 0)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "bar")
	c.Assert(s.writeCalled, Equals, 1)
}

func (s *transactionTestSuite) TestCommitEnforcesDatabagSizeLimit(c *C) {
	const testMaxDatabagSize = 1024
	restore := confdbstate.MockMaxDatabagSize(testMaxDatabagSize)
	defer restore()

	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), strings.Repeat("a", testMaxDatabagSize))
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, testutil.ErrorIs, &confdbstate.DatabagSizeError{})
	c.Assert(err, ErrorMatches, fmt.Sprintf(`databag size \d+ exceeds maximum size %d bytes`, testMaxDatabagSize))
	c.Assert(s.writeCalled, Equals, 0)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	_, err = bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *transactionTestSuite) TestCommitPreservesPruningBoundaries(c *C) {
	schema, err := confdb.NewSchema("my-account", "my-confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "users[{n}].name", "storage": "users[{n}].name"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "users"), []any{
		map[string]any{"name": "first"},
		map[string]any{"name": "second"},
	})
	c.Assert(err, IsNil)
	err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	err = view.Unset(tx, "users[0].name", nil)
	c.Assert(err, IsNil)
	err = view.Set(tx, "users[0].name", "updated", nil)
	c.Assert(err, IsNil)

	users, err := tx.Get(parsePath(c, "users"), nil)
	c.Assert(err, IsNil)
	c.Assert(users, DeepEquals, []any{map[string]any{"name": "updated"}})

	// Commit and read back to make sure pruning was captured as an operation.
	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	users, err = bag.Get(parsePath(c, "users"), nil)
	c.Assert(err, IsNil)
	c.Assert(users, DeepEquals, []any{map[string]any{"name": "updated"}})
}

func (s *transactionTestSuite) TestGetReadsUncommitted(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "baz")
	c.Assert(err, IsNil)

	// nothing was committed
	c.Assert(s.writeCalled, Equals, 0)

	// but Data shows uncommitted data
	c.Assert(txData(c, tx), Equals, `{"foo":"baz"}`)

	val, err := tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "baz")
}

func (s *transactionTestSuite) TestResolveReadsUncommitted(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "items"), map[string]any{
		"first":  map[string]any{"kind": "remove", "value": "one"},
		"second": map[string]any{"kind": "keep", "value": "two"},
	})
	c.Assert(err, IsNil)

	paths, err := tx.ResolveRemoval(
		parsePath(c, "items.{item}[.kind={kind}].value"),
		map[string]any{"kind": "remove"},
	)
	c.Assert(err, IsNil)
	c.Assert(paths, HasLen, 1)
	c.Assert(confdb.JoinAccessors(paths[0]), Equals, "items.first.value")

	for _, skipMissing := range []bool{false, true} {
		resolve := tx.ResolveWrite
		if skipMissing {
			resolve = tx.ResolveRemoval
		}
		paths, err := resolve(
			parsePath(c, "items.{item}[.kind={kind}].missing"),
			map[string]any{"kind": "remove"},
		)
		c.Assert(err, IsNil)
		if skipMissing {
			c.Check(paths, HasLen, 0)
		} else {
			c.Assert(paths, HasLen, 1)
			c.Check(confdb.JoinAccessors(paths[0]), Equals, "items.first.missing")
		}
	}
}

type failingSchema struct {
	err error
}

func (f *failingSchema) Validate([]byte) error {
	return f.err
}

func (f *failingSchema) SchemaAt(path []confdb.Accessor) ([]confdb.DatabagSchema, error) {
	return []confdb.DatabagSchema{f}, nil
}

func (f *failingSchema) Type() confdb.SchemaType                 { return confdb.Any }
func (f *failingSchema) Ephemeral() bool                         { return false }
func (f *failingSchema) NestedEphemeral() bool                   { return false }
func (f *failingSchema) Visibility() confdb.Visibility           { return confdb.DefaultVisibility }
func (f *failingSchema) NestedVisibility(confdb.Visibility) bool { return false }
func (f *failingSchema) PruneByVisibility(_ []confdb.Accessor, _ []confdb.Visibility, data []byte) ([]byte, error) {
	return data, nil
}

func (s *transactionTestSuite) TestRollBackOnCommitError(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, &failingSchema{err: errors.New("expected error")})
	c.Assert(err, ErrorMatches, "expected error")

	// nothing was committed
	c.Assert(s.writeCalled, Equals, 0)
	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	_, err = bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	// but subsequent Gets still read the uncommitted values
	val, err := tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "bar")
}

func (s *transactionTestSuite) TestManyWrites(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)
	err = tx.Set(parsePath(c, "foo"), "baz")
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	c.Assert(s.writeCalled, Equals, 1)

	// writes are applied in chronological order
	c.Assert(txData(c, tx), Equals, `{"foo":"baz"}`)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "baz")
}

func (s *transactionTestSuite) TestCommittedIncludesRecentWrites(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	c.Assert(s.readCalled, Equals, 1)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "bar"), "baz")
	c.Assert(err, IsNil)
	err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	// databag was read from state before writing
	c.Assert(s.readCalled, Equals, 2)
	c.Assert(s.writeCalled, Equals, 1)

	// writes are applied in chronological order
	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "bar")

	// contains recent values not written by the transaction
	value, err = bag.Get(parsePath(c, "bar"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "baz")
}

func (s *transactionTestSuite) TestCommittedIncludesPreviousCommit(c *C) {
	txOne, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	txTwo, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = txOne.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	err = txTwo.Set(parsePath(c, "bar"), "baz")
	c.Assert(err, IsNil)

	err = txOne.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "bar")

	value, err = bag.Get(parsePath(c, "bar"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(value, IsNil)

	err = txTwo.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err = bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "bar")

	value, err = bag.Get(parsePath(c, "bar"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "baz")
}

func (s *transactionTestSuite) TestTransactionBagReadError(c *C) {
	var readErr error
	restore := confdbstate.MockReadDatabag(func(st *state.State, account, confdbName string) (confdb.JSONDatabag, error) {
		return nil, readErr
	})
	defer restore()

	txOne, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	readErr = errors.New("expected")
	// Commit()'s databag read fails
	err = txOne.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, "expected")

	// NewTransaction()'s databag read fails
	txOne, err = confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, ErrorMatches, "expected")
}

func (s *transactionTestSuite) TestTransactionBagWriteError(c *C) {
	writeErr := errors.New("expected")
	restore := confdbstate.MockWriteDatabag(func(st *state.State, bag confdb.JSONDatabag, account, confdbName string) error {
		return writeErr
	})
	defer restore()

	txOne, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	// Commit()'s databag write fails
	err = txOne.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, "expected")
}

func (s *transactionTestSuite) TestTransactionReadsIsolated(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	_, err = tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *transactionTestSuite) TestUnset(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err := confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	val, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "bar")

	err = tx.Unset(parsePath(c, "foo"))
	c.Assert(err, IsNil)

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	_, err = bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *transactionTestSuite) TestSerializable(c *C) {
	bag := confdb.NewJSONDatabag()
	err := bag.Set(parsePath(c, "other"), "value")
	c.Assert(err, IsNil)

	err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	jsonData, err := json.Marshal(tx)
	c.Assert(err, IsNil)

	tx = nil
	err = json.Unmarshal(jsonData, &tx)
	c.Assert(err, IsNil)

	// transaction operations are preserved
	val, err := tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "bar")

	// we can commit as normal
	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "bar")

	value, err = bag.Get(parsePath(c, "other"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, Equals, "value")
}

func (s *transactionTestSuite) TestMarshallingPreservesPruningOrder(c *C) {
	bag := confdb.NewJSONDatabag()
	err := bag.Set(parsePath(c, "users"), []any{
		map[string]any{"name": "first"},
		map[string]any{"name": "second"},
	})
	c.Assert(err, IsNil)
	err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	err = tx.Unset(parsePath(c, "users[0].name"))
	c.Assert(err, IsNil)
	err = tx.PruneEmpty()
	c.Assert(err, IsNil)

	jsonData, err := json.Marshal(tx)
	c.Assert(err, IsNil)
	c.Assert(string(jsonData), Matches, `.*"operations":\[\{"operation":"unset","path":"users\[0\]\.name"\},\{"operation":"prune-empty"\}\].*`)

	tx = nil
	err = json.Unmarshal(jsonData, &tx)
	c.Assert(err, IsNil)
	err = tx.Set(parsePath(c, "users[0].name"), "updated")
	c.Assert(err, IsNil)

	paths := tx.AlteredPaths()
	c.Assert(paths, HasLen, 2)
	c.Assert(confdb.JoinAccessors(paths[0]), Equals, "users[0].name")
	c.Assert(confdb.JoinAccessors(paths[1]), Equals, "users[0].name")

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)
	users, err := bag.Get(parsePath(c, "users"), nil)
	c.Assert(err, IsNil)
	c.Assert(users, DeepEquals, []any{map[string]any{"name": "updated"}})
}

func (s *transactionTestSuite) TestSerializableUnsetDifferentPaths(c *C) {
	type testcase struct {
		path  string
		value any
	}

	tcs := []testcase{
		{
			path:  "foo",
			value: "bar",
		},
		{
			path:  "foo.{bar}",
			value: map[string]any{"bar": "a", "baz": "b"},
		},
		{
			path:  "foo[{n}]",
			value: []any{"a", "b"},
		},
		{
			path:  "foo[1]",
			value: []any{"a", "b"},
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("testcase %d/%d", i+1, len(tcs))

		bag := confdb.NewJSONDatabag()
		err := bag.Set(parsePath(c, "foo"), tc.value)
		c.Assert(err, IsNil, cmt)

		err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
		c.Assert(err, IsNil, cmt)

		tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
		c.Assert(err, IsNil, cmt)

		err = tx.Unset(parsePath(c, tc.path))
		c.Assert(err, IsNil, cmt)

		jsonData, err := json.Marshal(tx)
		c.Assert(err, IsNil, cmt)

		tx = nil
		err = json.Unmarshal(jsonData, &tx)
		c.Assert(err, IsNil, cmt)

		// transaction operations are preserved
		_, err = tx.Get(parsePath(c, tc.path), nil)
		c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{}, cmt)

		// we can commit as normal
		err = tx.Commit(s.state, confdb.NewJSONSchema())
		c.Assert(err, IsNil, cmt)

		bag, err = confdbstate.ReadDatabag(s.state, "my-account", "my-confdb")
		c.Assert(err, IsNil, cmt)

		_, err = bag.Get(parsePath(c, tc.path), nil)
		c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{}, cmt)
	}
}

func txData(c *C, tx *confdbstate.Transaction) string {
	data, err := tx.Data()
	c.Assert(err, IsNil)
	return string(data)
}

func (s *transactionTestSuite) TestAbortPreventsReadsAndWrites(c *C) {
	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	val, err := tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, IsNil)
	c.Check(val, Equals, "bar")

	tx.Abort("my-snap", "don't like the changes")

	snap, reason := tx.AbortInfo()
	c.Assert(reason, Equals, "don't like the changes")
	c.Assert(snap, Equals, "my-snap")

	err = tx.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, ErrorMatches, "cannot write to aborted transaction")

	err = tx.Reset(s.state)
	c.Assert(err, ErrorMatches, "cannot write to aborted transaction")

	err = tx.Unset(parsePath(c, "foo"))
	c.Assert(err, ErrorMatches, "cannot write to aborted transaction")

	_, err = tx.Get(parsePath(c, "foo"), nil)
	c.Assert(err, ErrorMatches, "cannot read from aborted transaction")

	_, err = tx.ResolveRemoval(parsePath(c, "foo"), nil)
	c.Assert(err, ErrorMatches, "cannot read from aborted transaction")

	_, err = tx.ResolveWrite(parsePath(c, "foo"), nil)
	c.Assert(err, ErrorMatches, "cannot read from aborted transaction")

	_, err = tx.Data()
	c.Assert(err, ErrorMatches, "cannot read from aborted transaction")

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, "cannot commit aborted transaction")
}

func (s *transactionTestSuite) TestTransactionPrevious(c *C) {
	bag := confdb.NewJSONDatabag()
	err := bag.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	err = confdbstate.WriteDatabag(s.state, bag, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	tx, err := confdbstate.NewTransaction(s.state, "my-account", "my-confdb")
	c.Assert(err, IsNil)

	err = tx.Set(parsePath(c, "foo"), "baz")
	c.Assert(err, IsNil)

	checkPrevious := func() {
		previousBag := tx.Previous()
		val, err := previousBag.Get(parsePath(c, "foo"), nil)
		c.Assert(err, IsNil)
		c.Check(val, Equals, "bar")
	}
	checkPrevious()

	err = tx.Commit(s.state, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	checkPrevious()
}
