// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2022-2024 Canonical Ltd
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

package confdb_test

import (
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/confdb"
	"github.com/snapcore/snapd/testutil"
)

type viewSuite struct{}

func Test(t *testing.T) { TestingT(t) }

var _ = Suite(&viewSuite{})

type failingSchema struct {
	err error
}

func (f *failingSchema) Validate([]byte) error { return f.err }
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

func parsePath(c *C, path string) []confdb.Accessor {
	accs, err := confdb.ParsePathIntoAccessors(path, confdb.ParseOptions{AllowPlaceholders: true})
	c.Assert(err, IsNil)
	return accs
}

func joinPaths(paths [][]confdb.Accessor) []string {
	joined := make([]string, len(paths))
	for i, path := range paths {
		joined[i] = confdb.JoinAccessors(path)
	}
	return joined
}

func (*viewSuite) TestNewConfdb(c *C) {
	type testcase struct {
		confdb map[string]any
		err    string
	}

	tcs := []testcase{
		{
			err: `cannot define confdb schema: no views`,
		},
		{
			confdb: map[string]any{"0-a": map[string]any{}},
			err:    `cannot define view "0-a": name must conform to [a-z](?:-?[a-z0-9])*`,
		},
		{
			confdb: map[string]any{"bar": "baz"},
			err:    `cannot define view "bar": view must be non-empty map`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{}},
			err:    `cannot define view "bar": view must be non-empty map`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": "bar"}},
			err:    `cannot define view "bar": view rules must be non-empty list`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{}}},
			err:    `cannot define view "bar": view rules must be non-empty list`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{"a"}}},
			err:    `cannot define view "bar": each view rule should be a map`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{}}}},
			err:    `cannot define view "bar": view rules must have a "storage" field`,
		},

		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{"request": "foo", "storage": 1}}}},
			err:    `cannot define view "bar": "storage" must be a string`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{"storage": "foo", "request": 1}}}},
			err:    `cannot define view "bar": "request" must be a string`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{"storage": "foo", "request": ""}}}},
			err:    `cannot define view "bar": view rules' "request" field must be non-empty, if it exists`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{"request": "foo", "storage": 1}}}},
			err:    `cannot define view "bar": "storage" must be a string`,
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "b"},
						map[string]any{"request": "a", "storage": "c"},
					},
				},
			},
			err: `cannot define view "bar": cannot have several reading rules with the same "request" field`,
		},
		{
			confdb: map[string]any{"bar": map[string]any{"rules": []any{map[string]any{"request": "foo", "storage": "bar", "access": 1}}}},
			err:    `cannot define view "bar": "access" must be a string`,
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "c", "access": "write"},
						map[string]any{"request": "a", "storage": "b"},
					},
				},
			},
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.{bar}[{bar}]", "storage": "foo[{bar}].{bar}"},
					},
				},
			},
			err: `cannot define view "bar": cannot use same name "bar" for key and index placeholder: a.{bar}[{bar}]`,
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "{bar}.a.{bar}", "storage": "foo.{bar}"},
					},
				},
			},
			err: `cannot define view "bar": request cannot have more than one placeholder with the same name "bar": {bar}.a.{bar}`,
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.{bar}", "storage": "foo.{bar}.{bar}"},
					},
				},
			},
		},
		{
			confdb: map[string]any{
				"bar": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.b", "storage": "[1].b"},
					},
				},
			},
			err: `cannot define view "bar": invalid storage "[1].b": cannot have empty subkeys`,
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("test number %d", i+1)
		confdb, err := confdb.NewSchema("acc", "foo", tc.confdb, confdb.NewJSONSchema())
		if tc.err != "" {
			c.Assert(err, NotNil, cmt)
			c.Assert(err.Error(), Equals, tc.err, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
			c.Check(confdb, NotNil, cmt)
		}
	}
}

func (*viewSuite) TestSchemaIsSystem(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"storage": "foo"},
			},
		},
	}

	db, err := confdb.NewSchema("system", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	c.Check(db.IsSystem(), Equals, true)

	db, err = confdb.NewSchema("other", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	c.Check(db.IsSystem(), Equals, false)
}

func (s *viewSuite) TestMissingRequestDefaultsToStorage(c *C) {
	databag := confdb.NewJSONDatabag()
	views := map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"storage": "a.b"},
			},
		},
	}
	db, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := db.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "a.b", "value", nil)
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"a": map[string]any{
			"b": "value",
		},
	})
}

func (s *viewSuite) TestConfdbSchemaWithSample(c *C) {
	views := map[string]any{
		"wifi-setup": map[string]any{
			"rules": []any{
				map[string]any{"request": "ssids", "storage": "wifi.ssids"},
				map[string]any{"access": "read-write", "request": "ssid", "storage": "wifi.ssid"},
				map[string]any{"access": "write", "request": "password", "storage": "wifi.psk"},
				map[string]any{"access": "read", "request": "status", "storage": "wifi.status"},
				map[string]any{"request": "private.{key}", "storage": "wifi.{key}"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("other")
	c.Assert(view, IsNil)
	view = schema.View("wifi-setup")
	c.Assert(view, NotNil)
	c.Assert(view.Schema(), Equals, schema)
	c.Assert(schema.ID(), Equals, confdb.SchemaID{Account: "acc", Name: "foo"})
}

func (s *viewSuite) TestAccessTypes(c *C) {
	type testcase struct {
		access string
		err    bool
	}

	for _, t := range []testcase{
		{
			access: "read",
		},
		{
			access: "write",
		},
		{
			access: "read-write",
		},
		{
			access: "",
		},
		{
			access: "invalid",
			err:    true,
		},
	} {
		schema, err := confdb.NewSchema("acc", "foo", map[string]any{
			"bar": map[string]any{
				"rules": []any{
					map[string]any{"request": "a", "storage": "b", "access": t.access},
				},
			},
		}, confdb.NewJSONSchema())

		cmt := Commentf("\"%s access\" sub-test failed", t.access)
		if t.err {
			c.Assert(err, ErrorMatches, fmt.Sprintf(`.*expected 'access' to be either "read-write", "read", "write" or empty but was %q`, t.access), cmt)
			c.Check(schema, IsNil, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
			c.Check(schema, NotNil, cmt)
		}
	}
}

func (*viewSuite) TestGetAndSetViews(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("system", "network", map[string]any{
		"wifi-setup": map[string]any{
			"rules": []any{
				map[string]any{"request": "ssids", "storage": "wifi.ssids"},
				map[string]any{"request": "ssid", "storage": "wifi.ssid"},
				map[string]any{"request": "top-level", "storage": "top-level"},
				map[string]any{"request": "dotted.path", "storage": "dotted"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("wifi-setup")

	// nested string value
	err = view.Set(databag, "ssid", "my-ssid", nil)
	c.Assert(err, IsNil)

	ssid, err := view.Get(databag, "ssid", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Check(ssid, DeepEquals, "my-ssid")

	// nested list value
	err = view.Set(databag, "ssids", []string{"one", "two"}, nil)
	c.Assert(err, IsNil)

	ssids, err := view.Get(databag, "ssids", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Check(ssids, DeepEquals, []any{"one", "two"})

	// top-level string
	err = view.Set(databag, "top-level", "randomValue", nil)
	c.Assert(err, IsNil)

	topLevel, err := view.Get(databag, "top-level", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Check(topLevel, DeepEquals, "randomValue")

	// dotted request paths are permitted
	err = view.Set(databag, "dotted.path", 3, nil)
	c.Assert(err, IsNil)

	num, err := view.Get(databag, "dotted.path", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Check(num, DeepEquals, float64(3))
}

func (*viewSuite) TestSetWithNilValueFail(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("system", "test", map[string]any{
		"test": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("test")

	err = view.Set(databag, "foo", "value", nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "foo", nil, nil)
	c.Assert(err, ErrorMatches, `internal error: Set value cannot be nil`)

	ssid, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Check(ssid, DeepEquals, "value")
}

func (s *viewSuite) TestConfdbNotFoundErrors(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{"request": "top-level", "storage": "top-level"},
				map[string]any{"request": "nested", "storage": "top.nested-one"},
				map[string]any{"request": "other-nested", "storage": "top.nested-two"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("bar")

	_, err = view.Get(databag, "missing", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoMatchError{})
	c.Assert(err, ErrorMatches, `cannot get "missing" through acc/foo/bar: no matching rule`)

	err = view.Set(databag, "missing", "thing", nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoMatchError{})
	c.Assert(err, ErrorMatches, `cannot set "missing" through acc/foo/bar: no matching rule`)

	err = view.Unset(databag, "missing", nil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoMatchError{})
	c.Assert(err, ErrorMatches, `cannot unset "missing" through acc/foo/bar: no matching rule`)

	_, err = view.Get(databag, "top-level", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(err, ErrorMatches, `cannot get "top-level" through acc/foo/bar: no data`)

	_, err = view.Get(databag, "", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(err, ErrorMatches, `cannot get acc/foo/bar: no data`)

	err = view.Set(databag, "nested", "thing", nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "nested", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "other-nested", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(err, ErrorMatches, `cannot get "other-nested" through acc/foo/bar: no data`)
}

func (s *viewSuite) TestConfdbNoMatchAllSubkeyTypes(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.{b}[{m}][{n}]", "storage": "a.{b}[{m}][{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("bar")

	// check each sub-key in the rule path rejects an unmatchable request
	for _, request := range []string{"b", "a[1]", "a.b.c", "a.b[1].d"} {
		_, err = view.Get(databag, request, nil, confdb.AdminAccess)
		c.Assert(err, testutil.ErrorIs, &confdb.NoMatchError{})
		c.Assert(err.Error(), Equals, fmt.Sprintf(`cannot get %q through acc/foo/bar: no matching rule`, request))
	}

	// but they accept the right request
	_, err = view.Get(databag, "a.b[1][0]", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestViewBadRead(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{"request": "one", "storage": "one"},
				map[string]any{"request": "onetwo", "storage": "one.two"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("bar")
	err = view.Set(databag, "one", "foo", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "onetwo", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot decode databag at path "one": expected container type but got string`)
}

func (s *viewSuite) TestViewAccessControl(c *C) {
	for _, t := range []struct {
		access string
		getErr string
		setErr string
	}{
		{
			access: "read-write",
		},
		{
			// defaults to "read-write"
			access: "",
		},
		{
			access: "read",
			// non-access control error, access ok
			getErr: `cannot get "foo" through acc/confdb/foo: no data`,
			setErr: `cannot set "foo" through acc/confdb/foo: no matching rule`,
		},
		{
			access: "write",
			getErr: `cannot get "foo" through acc/confdb/foo: no matching rule`,
		},
	} {
		cmt := Commentf("sub-test with %q access failed", t.access)
		databag := confdb.NewJSONDatabag()
		schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"rules": []any{
					map[string]any{"request": "foo", "storage": "foo", "access": t.access},
				},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, IsNil)

		view := schema.View("foo")

		err = view.Set(databag, "foo", "thing", nil)
		if t.setErr != "" {
			c.Assert(err.Error(), Equals, t.setErr, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}

		_, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
		if t.getErr != "" {
			c.Assert(err.Error(), Equals, t.getErr, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}
	}
}

type witnessDatabag struct {
	bag              confdb.Databag
	getPath, setPath string
	unsetPaths       []string
	resolveResults   map[string][][]confdb.Accessor
}

func newWitnessDatabag(bag confdb.Databag) *witnessDatabag {
	return &witnessDatabag{bag: bag}
}

func (s *witnessDatabag) Get(path []confdb.Accessor, _ map[string]any) (any, error) {
	s.getPath = confdb.JoinAccessors(path)
	return s.bag.Get(path, nil)
}

func (s *witnessDatabag) Set(path []confdb.Accessor, value any) error {
	s.setPath = confdb.JoinAccessors(path)
	return s.bag.Set(path, value)
}

func (s *witnessDatabag) ResolveRemoval(path []confdb.Accessor, constraints map[string]any) ([][]confdb.Accessor, error) {
	if s.resolveResults != nil {
		return s.resolveResults[confdb.JoinAccessors(path)], nil
	}
	return s.bag.ResolveRemoval(path, constraints)
}

func (s *witnessDatabag) ResolveWrite(path []confdb.Accessor, constraints map[string]any) ([][]confdb.Accessor, error) {
	if s.resolveResults != nil {
		return s.resolveResults[confdb.JoinAccessors(path)], nil
	}
	return s.bag.ResolveWrite(path, constraints)
}

func (s *witnessDatabag) Unset(path []confdb.Accessor) error {
	s.setPath = confdb.JoinAccessors(path)
	s.unsetPaths = append(s.unsetPaths, s.setPath)
	return s.bag.Unset(path)
}

func (s *witnessDatabag) Data() ([]byte, error) {
	return s.bag.Data()
}

func (s *witnessDatabag) PruneEmpty() error {
	return s.bag.PruneEmpty()
}

// getLastPaths returns the last paths passed into Get and Set and resets them.
func (s *witnessDatabag) getLastPaths() (get, set string) {
	get, set = s.getPath, s.setPath
	s.getPath, s.setPath = "", ""
	return get, set
}

func (s *witnessDatabag) getUnsetPaths() []string {
	paths := s.unsetPaths
	s.unsetPaths = nil
	return paths
}

func (s *viewSuite) TestViewCheckAllConstraintsAreUsed(c *C) {
	for _, t := range []struct {
		testName         string
		op               string
		params           map[string]any
		rules            []any
		requests         []string
		constraints      map[string]any
		expectedErr      error
		expectedErrorMsg string
	}{
		{
			testName: "empty request: constraint for key placeholder",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.{bar}"},
			},
			requests:    nil,
			constraints: map[string]any{"bar": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: invalid request path",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo"},
			},
			requests:         []string{"123badPath"},
			constraints:      map[string]any{"bar": "value"},
			expectedErr:      &confdb.BadRequestError{},
			expectedErrorMsg: `.*invalid subkey "123badPath".*`,
		},
		{
			testName: "single request: no matching rule",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo"},
			},
			requests:         []string{"bar"},
			constraints:      map[string]any{"baz": "value"},
			expectedErr:      &confdb.NoMatchError{},
			expectedErrorMsg: `.*no matching rule.*`,
		},
		{
			testName: "single request: no constraints",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.{bar}"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint but no placeholders",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.bar"},
			},
			requests:         []string{"foo"},
			constraints:      map[string]any{"bar": "value"},
			expectedErr:      &confdb.UnmatchedConstraintsError{},
			expectedErrorMsg: `.*no placeholder for constraint "bar".*`,
		},
		{
			testName: "single request: constraint for key placeholder in unmatched suffix",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.{bar}.{baz}"},
			},
			requests:    []string{"foo.abc"},
			constraints: map[string]any{"baz": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint for key placeholder in matched path",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.{bar}.{baz}"},
			},
			requests:         []string{"foo.abc"},
			constraints:      map[string]any{"bar": "value"},
			expectedErr:      &confdb.UnmatchedConstraintsError{},
			expectedErrorMsg: `.*no placeholder for constraint "bar".*`,
		},
		{
			testName: "single request: constraint for key placeholder with different storage and request path lengths",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "{bar}"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{"bar": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint for index placeholder",
			op:       "get",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"storage": "foo.bar[{baz}]"},
			},
			requests:         []string{"foo"},
			constraints:      map[string]any{"baz": "1"},
			expectedErr:      &confdb.UnmatchedConstraintsError{},
			expectedErrorMsg: `.*no placeholder for constraint "baz".*`,
		},
		{
			testName: "single request: constraint for field filter of key placeholder in unmatched suffix",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}[.field={baz}]"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{"baz": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint for field filter of key placeholder in matched path",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}[.field={baz}]"},
			},
			requests:    []string{"foo.abc"},
			constraints: map[string]any{"baz": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint for field filter of index placeholder in unmatched suffix",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.abc[{bar}]", "storage": "foo.abc[{bar}][.field={baz}]"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{"baz": "value"},
			expectedErr: nil,
		},
		{
			testName: "single request: constraint for field filter of index placeholder in matched path",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.abc[{bar}]", "storage": "foo.abc[{bar}][.field={baz}]"},
			},
			requests:    []string{"foo.abc[1]"},
			constraints: map[string]any{"baz": "value"},
			expectedErr: nil,
		},
		{
			testName: "multiple requests: constraints for multiple matching rules' placeholders",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
				"uvw": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}[.field={baz}]"},
				map[string]any{"request": "foo.foo.{ggg}", "storage": "other.foo.{ggg}"},
				map[string]any{"request": "xyz.{bar}.abc[{pqr}]", "storage": "xyz.{bar}.abc[{pqr}][.field={uvw}]"},
			},
			requests:    []string{"foo", "xyz.xyz"},
			constraints: map[string]any{"bar": "value", "uvw": "value", "ggg": "value"},
			expectedErr: nil,
		},
		{
			testName: "multiple requests: constraint for no matching placeholder",
			op:       "get",
			params: map[string]any{
				"baz": map[string]any{},
				"uvw": map[string]any{},
			},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}[.field={baz}]"},
				map[string]any{"request": "xyz.{bar}.abc[{pqr}]", "storage": "xyz.{bar}.abc[{pqr}][.field={uvw}]"},
			},
			requests:         []string{"foo", "xyz"},
			constraints:      map[string]any{"ggg": "value", "hhh": "value"},
			expectedErr:      &confdb.UnmatchedConstraintsError{},
			expectedErrorMsg: `.*no placeholder for constraints "ggg", "hhh".*`,
		},
		{
			testName: "write: constraint for placeholder of read-write rule",
			op:       "set",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{"bar": "value"},
			expectedErr: nil,
		},
		{
			testName: "write: constraint for placeholder of write-only rule",
			op:       "set",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}", "access": "write"},
			},
			requests:    []string{"foo"},
			constraints: map[string]any{"bar": "value"},
			expectedErr: nil,
		},
		{
			testName: "write: constraint for placeholder of read-only rule",
			op:       "set",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}", "access": "read"},
			},
			requests:         []string{"foo"},
			constraints:      map[string]any{"bar": "value"},
			expectedErr:      &confdb.NoMatchError{},
			expectedErrorMsg: `cannot set "foo" through acc/foo/my-view: no matching rule`,
		},
		{
			testName: "write: constraint for no matching placeholder",
			op:       "set",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}"},
			},
			requests:         []string{"foo"},
			constraints:      map[string]any{"baz": "value"},
			expectedErr:      &confdb.UnmatchedConstraintsError{},
			expectedErrorMsg: `cannot set "foo" through acc/foo/my-view: no placeholder for constraint "baz"`,
		},
		{
			testName: "write: invalid request path",
			op:       "set",
			params:   map[string]any{},
			rules: []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}"},
			},
			requests:         []string{"123badPath"},
			constraints:      map[string]any{"bar": "value"},
			expectedErr:      &confdb.BadRequestError{},
			expectedErrorMsg: `cannot set "123badPath" through confdb view acc/foo/my-view: invalid subkey "123badPath"`,
		},
	} {
		cmt := Commentf("sub-test %q failed", t.testName)

		schema, err := confdb.NewSchema("acc", "foo", map[string]any{
			"my-view": map[string]any{
				"parameters": t.params,
				"rules":      t.rules,
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, IsNil)

		view := schema.View("my-view")
		err = view.CheckAllConstraintsAreUsed(t.op, t.requests, t.constraints)
		if t.expectedErr == nil {
			c.Assert(err, IsNil, cmt)
		} else {
			c.Assert(err, testutil.ErrorIs, t.expectedErr, cmt)
			c.Assert(err, ErrorMatches, t.expectedErrorMsg, cmt)
		}
	}
}

func (s *viewSuite) TestValidateConstraintsOK(c *C) {
	err := confdb.ValidateConstraints(map[string]any{
		"iface": "wlan0",
		"count": 1,
		"admin": true,
	})
	c.Assert(err, IsNil)
}

func (s *viewSuite) TestValidateConstraintsEmpty(c *C) {
	err := confdb.ValidateConstraints(nil)
	c.Assert(err, IsNil)
}

func (s *viewSuite) TestValidateConstraintsInvalid(c *C) {
	tests := []struct {
		name        string
		constraints map[string]any
		expectedErr string
	}{
		{
			name:        "null value",
			constraints: map[string]any{"iface": nil},
			expectedErr: `constraint value must be non-null scalar but parameter "iface" has null constraint`,
		},
		{
			name:        "array value",
			constraints: map[string]any{"iface": []any{"wlan0", "wlan1"}},
			expectedErr: `constraint value must be non-null scalar but parameter "iface" has array constraint`,
		},
		{
			name:        "map value",
			constraints: map[string]any{"iface": map[string]any{"name": "wlan0"}},
			expectedErr: `constraint value must be non-null scalar but parameter "iface" has map constraint`,
		},
	}

	for _, t := range tests {
		cmt := Commentf("%s test", t.name)
		err := confdb.ValidateConstraints(t.constraints)
		c.Assert(err, NotNil, cmt)
		c.Check(err, ErrorMatches, t.expectedErr, cmt)
	}
}

func (s *viewSuite) TestViewAssertionWithPlaceholder(c *C) {
	for _, t := range []struct {
		rule     map[string]any
		testName string
		request  string
		storage  string
	}{
		{
			testName: "placeholder last to mid",
			rule:     map[string]any{"request": "defaults.{foo}", "storage": "first.{foo}.last"},
			request:  "defaults.abc",
			storage:  "first.abc.last",
		},
		{
			testName: "placeholder first to last",
			rule:     map[string]any{"request": "{bar}.name", "storage": "first.{bar}"},
			request:  "foo.name",
			storage:  "first.foo",
		},
		{
			testName: "placeholder mid to first",
			rule:     map[string]any{"request": "first.{baz}.last", "storage": "{baz}.last"},
			request:  "first.foo.last",
			storage:  "foo.last",
		},
		{
			testName: "two placeholders in order",
			rule:     map[string]any{"request": "first.{foo}.{bar}", "storage": "{foo}.mid.{bar}"},
			request:  "first.one.two",
			storage:  "one.mid.two",
		},
		{
			testName: "two placeholders out of order",
			rule:     map[string]any{"request": "{foo}.mid1.{bar}", "storage": "{bar}.mid2.{foo}"},
			request:  "first2.mid1.two2",
			storage:  "two2.mid2.first2",
		},
		{
			testName: "one placeholder mapping to several",
			rule:     map[string]any{"request": "multi.{foo}", "storage": "{foo}.multi.{foo}"},
			request:  "multi.firstlast",
			storage:  "firstlast.multi.firstlast",
		},
	} {
		cmt := Commentf("sub-test %q failed", t.testName)

		schema, err := confdb.NewSchema("acc", "db", map[string]any{
			"foo": map[string]any{
				"rules": []any{t.rule},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, IsNil)
		view := schema.View("foo")

		databag := newWitnessDatabag(confdb.NewJSONDatabag())
		err = view.Set(databag, t.request, "expectedValue", nil)
		c.Assert(err, IsNil, cmt)

		value, err := view.Get(databag, t.request, nil, confdb.AdminAccess)
		c.Assert(err, IsNil, cmt)
		c.Assert(value, DeepEquals, "expectedValue", cmt)

		getPath, setPath := databag.getLastPaths()
		c.Assert(getPath, Equals, t.storage, cmt)
		c.Assert(setPath, Equals, t.storage, cmt)
	}
}

func (s *viewSuite) TestViewRequestAndStorageValidation(c *C) {
	type testcase struct {
		testName string
		request  string
		storage  string
		err      string
	}

	for _, tc := range []testcase{
		{
			testName: "empty subkeys in request",
			request:  "a..b", storage: "a.b", err: `invalid request "a..b": cannot have empty subkeys`,
		},
		{
			testName: "empty subkeys in path",
			request:  "a.b", storage: "c..b", err: `invalid storage "c..b": cannot have empty subkeys`,
		},
		{
			testName: "placeholder mismatch (same number)",
			request:  "bad.{foo}", storage: "bad.{bar}", err: `placeholder "foo" from request "bad.{foo}" is absent from storage "bad.{bar}"`,
		},
		{
			testName: "index placeholder mismatch",
			request:  "bad[{foo}]", storage: "bad[{bar}]", err: `placeholder "foo" from request "bad[{foo}]" is absent from storage "bad[{bar}]"`,
		},
		{
			testName: "index placeholder mismatch despite key placeholder with same name",
			request:  "bad[{foo}]", storage: "bad.{foo}", err: `request "bad[{foo}]" and storage "bad.{foo}" have mismatched placeholders`,
		},
		{
			testName: "repeated placeholder in request",
			request:  "{bar}.a.{bar}",
			storage:  "foo.{bar}",
			err:      `request cannot have more than one placeholder with the same name "bar": {bar}.a.{bar}`,
		},
		{
			testName: "repeated placeholder but in field and index",
			request:  "{bar}[{bar}]",
			storage:  "{bar}[{bar}]",
			err:      `cannot use same name "bar" for key and index placeholder: {bar}[{bar}]`,
		},
		{
			testName: "placeholder mismatch (different number)",
			request:  "{foo}", storage: "{foo}.bad.{bar}", err: `request "{foo}" and storage "{foo}.bad.{bar}" have mismatched placeholders`,
		},
		{
			testName: "invalid character in request: $",
			request:  "a.b$", storage: "bad", err: `invalid request "a.b$": subkey "b$" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid character in storage path: é",
			request:  "a.b", storage: "a.é", err: `invalid storage "a.é": subkey "é" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid character in request: _",
			request:  "a.b_c", storage: "a.b-c", err: `invalid request "a.b_c": subkey "b_c" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid leading dash",
			request:  "-a", storage: "a", err: `invalid request "-a": subkey "-a" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid trailing dash",
			request:  "a", storage: "a-", err: `invalid storage "a-": subkey "a-" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "missing closing curly bracket",
			request:  "{a{", storage: "a", err: `invalid request "{a{": subkey "{a{" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "missing opening curly bracket",
			request:  "a", storage: "}a}", err: `invalid storage "}a}": subkey "}a}" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "curly brackets not wrapping subkey",
			request:  "a", storage: "a.b{a}c", err: `invalid storage "a.b{a}c": subkey "b{a}c" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid whitespace character",
			request:  "a. .c", storage: "a.b", err: `invalid request "a. .c": subkey " " must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			testName: "invalid terminating [ character",
			request:  "a[", storage: "a.b", err: `invalid request "a[": invalid subkey "["`,
		},
		{
			testName: "invalid terminating [ character",
			request:  "a[.foo", storage: "a.b", err: `invalid request "a[.foo": field filter terminated unexpectedly: must be in the format [.<field>={<param_name>}]`,
		},
	} {
		_, err := confdb.NewSchema("acc", "foo", map[string]any{
			"foo": map[string]any{
				"rules": []any{
					map[string]any{"request": tc.request, "storage": tc.storage},
				},
			},
		}, confdb.NewJSONSchema())

		cmt := Commentf("sub-test %q failed", tc.testName)
		c.Assert(err, NotNil, cmt)
		c.Assert(err.Error(), Equals, `cannot define view "foo": `+tc.err, cmt)
	}
}

func (s *viewSuite) TestViewUnsetTopLevelEntry(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "bar", "storage": "bar"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("my-view")
	err = view.Set(databag, "foo", "fval", nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "bar", "bval", nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "foo", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	value, err := view.Get(databag, "bar", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, "bval")
}

func (s *viewSuite) TestViewUnsetLeafWithSiblings(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"request": "bar", "storage": "foo.bar"},
				map[string]any{"request": "baz", "storage": "foo.baz"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("my-view")
	err = view.Set(databag, "bar", "barVal", nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "baz", "bazVal", nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "bar", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "bar", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	// doesn't affect the other leaf entry under "foo"
	value, err := view.Get(databag, "baz", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, "bazVal")
}

func (s *viewSuite) TestViewUnsetWithNestedEntry(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "bar", "storage": "foo.bar"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("my-view")
	err = view.Set(databag, "bar", "barVal", nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "foo", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	val, err = view.Get(databag, "bar", nil, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestViewUnsetLeafDoesntLeaveEmptyParentMap(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "foo.bar", "storage": "foo.bar"},
				map[string]any{"request": "a.{b}", "storage": "a.{b}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("my-view")

	// check we leave an empty map
	err = view.Set(databag, "foo.bar", "val", nil)
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, Not(HasLen), 0)

	err = view.Unset(databag, "foo.bar", nil)
	c.Assert(err, IsNil)

	value, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(value, IsNil)

	err = view.Set(databag, "a", map[string]any{"c": "d"}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "a.c", nil)
	c.Assert(err, IsNil)

	value, err = view.Get(databag, "a.c", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(value, IsNil)
}

func (s *viewSuite) TestViewUnsetLeafDoesntLeaveEmptyParentList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "b[{n}].c", "storage": "b[{n}].c"},
				map[string]any{"request": "c[{n}]", "storage": "b[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "b", []any{map[string]any{"c": "d"}, map[string]any{"c": "e"}}, nil)
	c.Assert(err, IsNil)

	// removing the map entry "c" removes the parent map and list as well
	err = view.Unset(bag, "b[1].c", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "b[1]", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(val, IsNil)

	// this will match b[{n}] and remove that map, removing the list as well
	err = view.Unset(bag, "c", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "b", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(val, IsNil)
}

func (s *viewSuite) TestViewUnsetAlreadyUnsetEntry(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "bar", "storage": "one.bar"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("my-view")
	err = view.Unset(databag, "foo", nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "bar", nil)
	c.Assert(err, IsNil)
}

func (s *viewSuite) TestJSONDatabagCopy(c *C) {
	bag := confdb.NewJSONDatabag()
	path := parsePath(c, "foo")
	err := bag.Set(path, "bar")
	c.Assert(err, IsNil)

	// precondition check
	data, err := bag.Data()
	c.Assert(err, IsNil)
	c.Assert(string(data), Equals, `{"foo":"bar"}`)

	bagCopy := bag.Copy()
	data, err = bagCopy.Data()
	c.Assert(err, IsNil)
	c.Assert(string(data), Equals, `{"foo":"bar"}`)

	// changes in the copied bag don't affect the original
	err = bagCopy.Set(path, "baz")
	c.Assert(err, IsNil)

	data, err = bag.Data()
	c.Assert(err, IsNil)
	c.Assert(string(data), Equals, `{"foo":"bar"}`)

	// and vice-versa
	err = bag.Set(path, "zab")
	c.Assert(err, IsNil)

	data, err = bagCopy.Data()
	c.Assert(err, IsNil)
	c.Assert(string(data), Equals, `{"foo":"baz"}`)
}

func (s *viewSuite) TestViewGetResultNamespaceMatchesRequest(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{"request": "one", "storage": "one"},
				map[string]any{"request": "one.two", "storage": "one.two"},
				map[string]any{"request": "onetwo", "storage": "one.two"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("bar")
	err = databag.Set(parsePath(c, "one"), map[string]any{"two": "value"})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "one.two", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, "value")

	value, err = view.Get(databag, "onetwo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	// the key matches the request, not the storage storage
	c.Assert(value, DeepEquals, "value")

	value, err = view.Get(databag, "one", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"two": "value"})
}

func (s *viewSuite) TestViewGetMatchesOnPrefix(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"statuses": map[string]any{
			"rules": []any{
				map[string]any{"request": "snapd.status", "storage": "snaps.snapd.status"},
				map[string]any{"request": "snaps", "storage": "snaps"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("statuses")
	err = view.Set(databag, "snaps", map[string]map[string]any{
		"snapd":   {"status": "active", "version": "1.0"},
		"firefox": {"status": "inactive", "version": "9.0"},
	}, nil)
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "snapd.status", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, "active")

	value, err = view.Get(databag, "snapd", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"status": "active"})
}

func (s *viewSuite) TestViewUnsetValidates(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"test": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
			},
		},
	}, &failingSchema{err: errors.New("boom")})
	c.Assert(err, IsNil)

	view := schema.View("test")
	err = view.Unset(databag, "foo", nil)
	c.Assert(err, ErrorMatches, `cannot unset data: boom`)
}

func (s *viewSuite) TestViewUnsetSkipsReadOnly(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"test": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo", "access": "read"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("test")
	err = view.Unset(databag, "foo", nil)
	c.Assert(err, ErrorMatches, `cannot unset "foo" through acc/confdb/test: no matching rule`)
}

func (s *viewSuite) TestViewGetNoMatchRequestLongerThanPattern(c *C) {
	databag := confdb.NewJSONDatabag()
	db, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"statuses": map[string]any{
			"rules": []any{
				map[string]any{"request": "snapd", "storage": "snaps.snapd"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := db.View("statuses")
	err = view.Set(databag, "snapd", map[string]any{
		"status": "active", "version": "1.0",
	}, nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "snapd.status", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoMatchError{})
}

func (s *viewSuite) TestViewManyPrefixMatches(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"statuses": map[string]any{
			"rules": []any{
				map[string]any{"request": "status.firefox", "storage": "snaps.firefox.status"},
				map[string]any{"request": "status.snapd", "storage": "snaps.snapd.status"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("statuses")
	err = view.Set(databag, "status.firefox", "active", nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "status.snapd", "disabled", nil)
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "status", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals,
		map[string]any{
			"snapd":   "disabled",
			"firefox": "active",
		})
}

func (s *viewSuite) TestViewCombineNamespacesInPrefixMatches(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"statuses": map[string]any{
			"rules": []any{
				map[string]any{"request": "status.foo.bar.firefox", "storage": "snaps.firefox.status"},
				map[string]any{"request": "status.foo.snapd", "storage": "snaps.snapd.status"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "snaps"), map[string]any{
		"firefox": map[string]any{
			"status": "active",
		},
		"snapd": map[string]any{
			"status": "disabled",
		},
	})
	c.Assert(err, IsNil)

	view := schema.View("statuses")

	value, err := view.Get(databag, "status", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals,
		map[string]any{
			"foo": map[string]any{
				"bar": map[string]any{
					"firefox": "active",
				},
				"snapd": "disabled",
			},
		})
}

func (s *viewSuite) TestGetScalarOverwritesLeafOfMapValue(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"motors": map[string]any{
			"rules": []any{
				map[string]any{"request": "motors.a.speed", "storage": "new-speed.a"},
				map[string]any{"request": "motors", "storage": "motors"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "motors"), map[string]any{
		"a": map[string]any{
			"speed": 100,
		},
	})
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "new-speed"), map[string]any{
		"a": 101.5,
	})
	c.Assert(err, IsNil)

	view := schema.View("motors")

	value, err := view.Get(databag, "motors", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"a": map[string]any{"speed": 101.5}})
}

func (s *viewSuite) TestGetSingleScalarOk(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "foo"), "bar")
	c.Assert(err, IsNil)

	view := schema.View("foo")

	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, "bar")
}

func (s *viewSuite) TestGetMatchScalarAndMapError(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "bar"},
				map[string]any{"request": "foo.baz", "storage": "baz"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "bar"), 1)
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "baz"), 2)
	c.Assert(err, IsNil)

	view := schema.View("foo")

	_, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot merge results of different types float64, map\[string\]interface {}`)
}

func (s *viewSuite) TestGetRulesAreSortedByParentage(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.bar.baz", "storage": "third"},
				map[string]any{"request": "foo", "storage": "first"},
				map[string]any{"request": "foo.bar", "storage": "second"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")

	err = databag.Set(parsePath(c, "first"), map[string]any{"bar": map[string]any{"baz": "first"}})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	// returned the value read by entry "foo"
	c.Assert(value, DeepEquals, map[string]any{"bar": map[string]any{"baz": "first"}})

	err = databag.Set(parsePath(c, "second"), map[string]any{"baz": "second"})
	c.Assert(err, IsNil)

	value, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	// the leaf is replaced by a value read from a rule that is nested
	c.Assert(value, DeepEquals, map[string]any{"bar": map[string]any{"baz": "second"}})

	err = databag.Set(parsePath(c, "third"), "third")
	c.Assert(err, IsNil)

	value, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	// lastly, it reads the value from "foo.bar.baz" the most nested entry
	c.Assert(value, DeepEquals, map[string]any{"bar": map[string]any{"baz": "third"}})
}

func (s *viewSuite) TestGetUnmatchedPlaceholderReturnsAll(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"snaps": map[string]any{
			"rules": []any{
				map[string]any{"request": "snaps.{snap}", "storage": "snaps.{snap}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("snaps")
	c.Assert(view, NotNil)

	err = databag.Set(parsePath(c, "snaps"), map[string]any{
		"snapd": 1,
		"foo": map[string]any{
			"bar": 2,
		},
	})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "snaps", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"snapd": float64(1), "foo": map[string]any{"bar": float64(2)}})
}

func (s *viewSuite) TestGetUnmatchedPlaceholdersWithNestedValues(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"statuses": map[string]any{
			"rules": []any{
				map[string]any{"request": "snaps.{snap}.status", "storage": "snaps.{snap}.status"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("statuses")
	c.Assert(view, NotNil)

	err = databag.Set(parsePath(c, "snaps"), map[string]any{
		"snapd": map[string]any{
			"status": "active",
		},
		"foo": map[string]any{
			"version": 2,
		},
	})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "snaps", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"snapd": map[string]any{"status": "active"}})
}

func (s *viewSuite) TestGetSeveralUnmatchedPlaceholders(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.{b}.c.{d}.e", "storage": "a.{b}.c.{d}.e"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = databag.Set(parsePath(c, "a"), map[string]any{
		"b1": map[string]any{
			"c": map[string]any{
				// the request can be fulfilled here
				"d1": map[string]any{
					"e": "end",
					"f": "not-included",
				},
				"d2": "f",
			},
			"x": 1,
		},
		"b2": map[string]any{
			"c": map[string]any{
				// but not here
				"d1": "e",
				"d2": "f",
			},
			"x": 1,
		},
	})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	expected := map[string]any{
		"b1": map[string]any{
			"c": map[string]any{
				"d1": map[string]any{
					"e": "end",
				},
			},
		},
	}
	c.Assert(value, DeepEquals, expected)
}

func (s *viewSuite) TestGetMergeAtDifferentLevels(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.{b}.c.{d}.e", "storage": "a.{b}.c.{d}.e"},
				map[string]any{"request": "a.{b}.c.{d}", "storage": "a.{b}.c.{d}"},
				map[string]any{"request": "a.{b}", "storage": "a.{b}"},
				map[string]any{"request": "a", "storage": "a"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = databag.Set(parsePath(c, "a"), map[string]any{
		"b": map[string]any{
			"c": map[string]any{
				"d": map[string]any{
					"e": "end",
				},
			},
		},
	})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	expected := map[string]any{
		"b": map[string]any{
			"c": map[string]any{
				"d": map[string]any{
					"e": "end",
				},
			},
		},
	}
	c.Assert(value, DeepEquals, expected)
}

func (s *viewSuite) TestBadRequestPaths(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.{b}.c", "storage": "a.{b}.c"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = databag.Set(parsePath(c, "a"), map[string]any{
		"b": map[string]any{
			"c": "value",
		},
	})
	c.Assert(err, IsNil)

	type testcase struct {
		request string
		errMsg  string
	}

	tcs := []testcase{
		{
			request: "a.",
			errMsg:  "cannot have empty subkeys",
		},
		{
			request: "a[",
			errMsg:  "invalid subkey \"[\"",
		},
		{
			request: "a[b",
			errMsg:  "invalid subkey \"[b\"",
		},
		{
			request: "a[b.c",
			errMsg:  "invalid subkey \"[b\"",
		},
		{
			request: "a.b.",
			errMsg:  "cannot have empty subkeys",
		},
		{
			request: ".a",
			errMsg:  "cannot have empty subkeys",
		},
		{
			request: ".",
			errMsg:  "cannot have empty subkeys",
		},
		{
			request: "a..b",
			errMsg:  "cannot have empty subkeys",
		},
		{
			request: "a.{b}",
			errMsg:  `invalid subkey "{b}": path only supports literal keys and indexes`,
		},
		{
			request: "a.-b",
			errMsg:  `invalid subkey "-b"`,
		},
		{
			request: "a.b-",
			errMsg:  `invalid subkey "b-"`,
		},
		{
			request: "0-b",
			errMsg:  `invalid subkey "0-b"`,
		},
	}

	for _, tc := range tcs {
		cmt := Commentf("test %q failed", tc.request)
		err = view.Set(databag, tc.request, "value", nil)
		c.Assert(err, NotNil, cmt)
		c.Assert(err.Error(), Equals, fmt.Sprintf(`cannot set %q through confdb view acc/confdb/foo: %s`, tc.request, tc.errMsg), cmt)

		_, err = view.Get(databag, tc.request, nil, confdb.AdminAccess)
		c.Assert(err, NotNil, cmt)
		c.Assert(err.Error(), Equals, fmt.Sprintf(`cannot get %q through confdb view acc/confdb/foo: %s`, tc.request, tc.errMsg), cmt)

		err = view.Unset(databag, tc.request, nil)
		c.Assert(err, NotNil, cmt)
		c.Assert(err.Error(), Equals, fmt.Sprintf(`cannot unset %q through confdb view acc/confdb/foo: %s`, tc.request, tc.errMsg), cmt)
	}

	cmt := Commentf("last test case failed")
	err = view.Set(databag, "", "value", nil)
	c.Assert(err, NotNil, cmt)
	c.Assert(err.Error(), Equals, `cannot set empty path through confdb view acc/confdb/foo`, cmt)
	c.Assert(err, testutil.ErrorIs, &confdb.BadRequestError{}, cmt)

	err = view.Unset(databag, "", nil)
	c.Assert(err, NotNil, cmt)
	c.Assert(err.Error(), Equals, `cannot unset empty path through confdb view acc/confdb/foo`, cmt)
	c.Assert(err, testutil.ErrorIs, &confdb.BadRequestError{}, cmt)

	value, err := view.Get(databag, "a.b.c", nil, confdb.AdminAccess)
	c.Assert(err, IsNil, cmt)
	c.Assert(value, Equals, "value", cmt)
}

func (s *viewSuite) TestSetAllowedOnSameRequestButDifferentPaths(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.b.c", "storage": "new", "access": "write"},
				map[string]any{"request": "a.b.c", "storage": "old", "access": "write"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "a.b.c", "value", nil)
	c.Assert(err, IsNil)

	stored, err := databag.Get(parsePath(c, "old"), nil)
	c.Assert(err, IsNil)
	c.Assert(stored, Equals, "value")

	stored, err = databag.Get(parsePath(c, "new"), nil)
	c.Assert(err, IsNil)
	c.Assert(stored, Equals, "value")
}

func (s *viewSuite) TestSetWritesToMoreNestedLast(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		// purposefully unordered to check that Set doesn't depend on well-ordered entries in assertions
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "snaps.snapd.name", "storage": "snaps.snapd.name"},
				map[string]any{"request": "snaps.snapd", "storage": "snaps.snapd"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "snaps.snapd", map[string]any{
		"name": "snapd",
	}, nil)
	c.Assert(err, IsNil)

	val, err := databag.Get(parsePath(c, "snaps"), nil)
	c.Assert(err, IsNil)

	c.Assert(val, DeepEquals, map[string]any{
		"snapd": map[string]any{
			"name": "snapd",
		},
	})
}

func (s *viewSuite) TestReadWriteRead(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.b.c", "storage": "a.b.c"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	initData := map[string]any{
		"b": map[string]any{
			"c": "end",
		},
	}

	err = databag.Set(parsePath(c, "a"), initData)
	c.Assert(err, IsNil)

	data, err := view.Get(databag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, initData)

	err = view.Set(databag, "a", data, nil)
	c.Assert(err, IsNil)

	data, err = view.Get(databag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, initData)
}

func (s *viewSuite) TestReadWriteSameDataAtDifferentLevels(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.b.c", "storage": "a.b.c"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")
	c.Assert(view, NotNil)

	initialData := map[string]any{
		"b": map[string]any{
			"c": "end",
		},
	}

	path := parsePath(c, "a")
	err = databag.Set(path, initialData)
	c.Assert(err, IsNil)

	for _, req := range []string{"a", "a.b", "a.b.c"} {
		val, err := view.Get(databag, req, nil, confdb.AdminAccess)
		c.Assert(err, IsNil)

		err = view.Set(databag, req, val, nil)
		c.Assert(err, IsNil)
	}

	data, err := databag.Get(path, nil)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, initialData)
}

func (s *viewSuite) TestSetValueMissingNestedLevels(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "a", "storage": "a", "content": []any{
						map[string]any{"request": "foo", "storage": "foo"},
						map[string]any{"request": "bar", "storage": "bar"},
					},
				},
				map[string]any{"request": "b[{n}]", "storage": "b[{n}]"},
				map[string]any{"request": "c.foo", "storage": "c.foo"},
				map[string]any{"request": "c.bar", "storage": "c.bar"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	resetData := func(cmt CommentInterface) {
		for _, req := range []string{"a", "c"} {
			err := view.Set(databag, req, map[string]any{
				"foo": "abc",
				"bar": "xyz",
			}, nil)
			c.Assert(err, IsNil, cmt)
		}
		err = view.Set(databag, "b", []any{"a"}, nil)
		c.Assert(err, IsNil, cmt)
	}

	type testcase struct {
		request string
		value   any
		err     string
	}

	tcs := []testcase{
		{
			request: "a",
			value: map[string]any{
				"foo": "cba",
			},
		},
		{
			request: "a",
			value: map[string]any{
				"bar": "zyx",
			},
		},
		{
			// this has no value for "a.foo" or "a.bar" but it still succeeds because
			// it matches "a" so it can set the whole object
			request: "a",
			value: map[string]any{
				"baz": "abc",
			},
		},
		{
			request: "a",
			value: map[string]any{
				"foo": "cba",
				"baz": "nope",
			},
		},
		{
			request: "a",
			value:   "foo",
			err:     `*expected map for unmatched request parts but got string`,
		},
		{
			request: "b",
			value:   "foo",
			err:     `*expected list for unmatched request parts but got string`,
		},
		{
			request: "c",
			value: map[string]any{
				"foo": "cba",
			},
		},
		{
			request: "c",
			value: map[string]any{
				"foo": "cba",
				"baz": "other",
			},
			// unlike the testcase that sets "a", this one fails because there's no rule
			// that uses "baz" and there's no rule for the  top-level object.
			err: `*value contains unused data: map\[baz:other\]`,
		},
	}

	// paths that were matched but have no corresponding value in the data are unset
	for i, tc := range tcs {
		cmt := Commentf("testcase %d/%d", i+1, len(tcs))
		resetData(cmt)

		err = view.Set(databag, tc.request, tc.value, nil)
		if tc.err != "" {
			c.Assert(err, ErrorMatches, tc.err, cmt)
			continue
		} else {
			c.Assert(err, IsNil, cmt)
		}

		value, err := view.Get(databag, tc.request, nil, confdb.AdminAccess)
		c.Assert(err, IsNil, cmt)
		c.Assert(value, DeepEquals, tc.value, cmt)
	}
}

func (s *viewSuite) TestRuleOrderingBySpecificityAndNestedness(c *C) {
	// Get reads by order of namespace (not path) nestedness and specificity.
	// More specific and more nested paths are sorted after less nested placeholder
	// ones. We're building a virtual document from locations in the storage that
	// may evolve over time so this allows us to replace "old" paths.
	databag := confdb.NewJSONDatabag()
	rules := []any{
		map[string]any{"request": "{foo}", "storage": "generic.{foo}"},
		map[string]any{"request": "foo", "storage": "specific"},
		map[string]any{"request": "foo.bar", "storage": "nested"},
	}

	// test that the sorting works regardless of how the rules are passed in
	rand.Shuffle(len(rules), func(i, j int) {
		rules[i], rules[j] = rules[j], rules[i]
	})

	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": rules,
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")
	c.Assert(view, NotNil)

	// only the generic path has data, so that's what we get
	err = databag.Set(parsePath(c, "generic.foo"), map[string]any{"bar": "first"})
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"bar": "first",
	})

	// a literal path is sorted after a placeholder one so it replaces that data
	err = databag.Set(parsePath(c, "specific"), map[string]any{"bar": "second"})
	c.Assert(err, IsNil)

	value, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"bar": "second",
	})

	err = databag.Set(parsePath(c, "nested"), "third")
	c.Assert(err, IsNil)

	// a more specific path is sorted after a less nested one
	value, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"bar": "third",
	})
}

func (s *viewSuite) TestSetValidateError(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "bar", "storage": "bar"},
			},
		},
	}, &failingSchema{err: errors.New("expected error")})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "bar", "baz", nil)
	c.Assert(err, ErrorMatches, "cannot write data: expected error")
}

func (s *viewSuite) TestSetOverwriteValueWithNewLevel(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a", "storage": "a"},
				map[string]any{"request": "c", "storage": "c"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("foo")

	// Note: this shouldn't be possible if the rules haven't changed but let's be
	// robust in case a confdb-schema is evolved to add nested values to previous paths
	bag := confdb.NewJSONDatabag()
	err = view.Set(bag, "a", "foo", nil)
	c.Assert(err, IsNil)

	err = view.Set(bag, "c", []any{"bar"}, nil)
	c.Assert(err, IsNil)

	// we publish a new schema adding some nesting to our rules
	schema, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a.b", "storage": "a.b"},
				map[string]any{"request": "c[{n}][{m}]", "storage": "c[{n}][{m}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view = schema.View("foo")

	// we can overwrite existing scalar values with nested maps and lists
	err = view.Set(bag, "a.b", "foo", nil)
	c.Assert(err, IsNil)

	err = view.Set(bag, "c[0][0]", "bar", nil)
	c.Assert(err, IsNil)

	data, err := view.Get(bag, "", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, map[string]any{
		"a": map[string]any{
			"b": "foo",
		},
		"c": []any{[]any{"bar"}},
	})
}

func (s *viewSuite) TestSetValidatesDataWithSchemaPass(c *C) {
	schema, err := confdb.ParseStorageSchema([]byte(`{
	"aliases": {
		"int-map": {
			"type": "map",
			"values": {
				"type": "int",
				"min": 0
			}
		},
		"str-array": {
			"type": "array",
			"values": {
				"type": "string"
			}
		}
	},
	"schema": {
		"foo": "${int-map}",
		"bar": "${str-array}"
	}
}`))
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	confdbSchema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "bar", "storage": "bar"},
			},
		},
	}, schema)
	c.Assert(err, IsNil)

	view := confdbSchema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]int{"a": 1, "b": 2}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "bar", []string{"one", "two"}, nil)
	c.Assert(err, IsNil)
}

func (s *viewSuite) TestSetPreCheckValueFailsIncompatibleTypes(c *C) {
	type schemaType struct {
		schemaStr string
		typ       string
		value     any
	}

	types := []schemaType{
		{
			schemaStr: `"int"`,
			typ:       "int",
			value:     int(0),
		},
		{
			schemaStr: `"number"`,
			typ:       "number",
			value:     float64(0),
		},
		{
			schemaStr: `"string"`,
			typ:       "string",
			value:     "foo",
		},
		{
			schemaStr: `"bool"`,
			typ:       "bool",
			value:     true,
		},
		{
			schemaStr: `{"type": "array", "values": "any"}`,
			typ:       "array",
			value:     []string{"foo"},
		},
		{
			schemaStr: `{"type": "map", "values": "any"}`,
			typ:       "map",
			value:     map[string]string{"foo": "bar"},
		},
	}

	for _, one := range types {
		for _, other := range types {
			if one.typ == other.typ || (one.typ == "int" && other.typ == "number") ||
				(one.typ == "number" && other.typ == "int") {
				continue
			}

			schema, err := confdb.ParseStorageSchema([]byte(fmt.Sprintf(`{
	"schema": {
		"foo": %s,
		"bar": %s
	}
}`, one.schemaStr, other.schemaStr)))
			c.Assert(err, IsNil)

			_, err = confdb.NewSchema("acc", "confdb", map[string]any{
				"foo": map[string]any{
					"rules": []any{
						map[string]any{"request": "foo", "storage": "foo", "access": "write"},
						map[string]any{"request": "foo", "storage": "bar", "access": "write"},
					},
				},
			}, schema)
			c.Assert(err, ErrorMatches, fmt.Sprintf(`.*storage paths "foo" and "bar" for request "foo" require incompatible types: %s != %s`, one.typ, other.typ))
		}
	}
}

func (s *viewSuite) TestSetPreCheckValueAllowsIntNumberMismatch(c *C) {
	schema, err := confdb.ParseStorageSchema([]byte(`{
	"schema": {
		"foo": "int",
		"bar": "number"
	}
}`))
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	confdbSchema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo", "access": "write"},
				map[string]any{"request": "foo", "storage": "bar", "access": "write"},
			},
		},
	}, schema)
	c.Assert(err, IsNil)

	view := confdbSchema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", 1, nil)
	c.Assert(err, IsNil)

	// the schema still checks the data at the end, so setting int schema to a float fails
	err = view.Set(databag, "foo", 1.1, nil)
	c.Assert(err, ErrorMatches, `.*cannot accept element in "foo": expected int type but value was number 1.1`)
}

func (*viewSuite) TestSetPreCheckMultipleAlternativeTypesFail(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": ["int", "bool"],
		"bar": ["string", {"type": "array", "values": "string"}, {"schema": {"baz":"string"}}]
	}
}`)
	schema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	_, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo", "access": "write"},
				map[string]any{"request": "foo", "storage": "bar", "access": "write"},
			},
		},
	}, schema)
	c.Assert(err, ErrorMatches, `.*storage paths "foo" and "bar" for request "foo" require incompatible types: \[int, bool\] != \[string, array, map\]`)
}

func (*viewSuite) TestAssertionRuleSchemaMismatch(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": "int",
		"bar": {
			"schema": {
				"b": "string"
			}
		}
	}
}`)
	schema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	confdbSchema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo.b.c", "access": "write"},
				map[string]any{"request": "foo", "storage": "bar.b.c", "access": "write"},
			},
		},
	}, schema)
	c.Assert(err, ErrorMatches, `.*storage path "foo.b.c" for request "foo" is invalid after "foo": cannot follow path beyond "int" type`)
	c.Assert(confdbSchema, IsNil)
}

func (*viewSuite) TestSchemaMismatchCheckDifferentLevelPaths(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"snaps": {
			"values": {
				"schema": {
					"status": {
						"type": "string"
					}
				}
			}
		}
	}
}`)
	schema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	_, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "snaps.{snap}", "storage": "snaps.{snap}"},
				map[string]any{"request": "snaps.{snap}.status", "storage": "snaps.{snap}.status"},
			},
		},
	}, schema)
	c.Assert(err, IsNil)
}

func (*viewSuite) TestSchemaMismatchPlaceholder(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"a": "string",
				"b": {
					"type": "array",
					"values": "string"
				}
			}
		},
		"baz": {
			"schema": {
				"a": "string",
				"b": "int"
			}
		}
	}
}`)
	schema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	_, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}[{n}]", "storage": "foo.{bar}[{n}]"},
			},
		},
	}, schema)
	c.Assert(err, IsNil)

	schemaStr = []byte(`{
	"schema": {
		"baz": {
			"schema": {
				"b": "int"
			}
		}
	}
}`)
	schema, err = confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	_, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "baz.{bar}[{n}]", "storage": "baz.{bar}[{n}]"},
			},
		},
	}, schema)
	c.Assert(err, ErrorMatches, `.*storage path "baz.{bar}\[{n}\]" for request "baz.{bar}\[{n}\]" is invalid after "baz.{bar}": cannot follow path beyond "int" type`)
}

func (*viewSuite) TestSchemaMismatchCheckMultipleAlternativeTypesHappy(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": ["int", "bool"],
		"bar": ["string", "bool"]
	}
}`)
	schema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	confdbSchema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo", "access": "write"},
				map[string]any{"request": "foo", "storage": "bar", "access": "write"},
			},
		},
	}, schema)
	c.Assert(err, IsNil)

	view := confdbSchema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", true, nil)
	c.Assert(err, IsNil)
}

func (s *viewSuite) TestSetUnmatchedPlaceholderLeaf(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": "value",
		"baz": "other",
	}, nil)
	c.Assert(err, IsNil)

	data, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, map[string]any{
		"bar": "value",
		"baz": "other",
	})
}

func (s *viewSuite) TestSetUnmatchedPlaceholderMidPath(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}.nested", "storage": "foo.{bar}.nested"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": map[string]any{"nested": "value"},
		"baz": map[string]any{"nested": "other"},
	}, nil)
	c.Assert(err, IsNil)

	data, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, map[string]any{
		"bar": map[string]any{"nested": "value"},
		"baz": map[string]any{"nested": "other"},
	})
}

func (s *viewSuite) TestSetManyUnmatchedPlaceholders(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}.a.{baz}", "storage": "foo.{bar}.{baz}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": map[string]any{"a": map[string]any{
			"c": "value",
			"d": "other",
		}},
		"b": map[string]any{"a": map[string]any{
			"e": "value",
			"f": "other",
		}},
	}, nil)
	c.Assert(err, IsNil)

	data, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(data, DeepEquals, map[string]any{
		"a": map[string]any{"a": map[string]any{
			"c": "value",
			"d": "other",
		}},
		"b": map[string]any{"a": map[string]any{
			"e": "value",
			"f": "other",
		}},
	})
}

func (s *viewSuite) TestUnsetUnmatchedPlaceholderLast(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo.{bar}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": "value",
		"baz": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "foo", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(err, ErrorMatches, `cannot get "foo" through acc/confdb/foo: no data`)
}

func (s *viewSuite) TestUnsetTopLevelUnmatchedPlaceholderLast(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}", "storage": "{bar}"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": "value",
		"baz": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "foo", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestUnsetUnmatchedPlaceholderMid(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "all.{bar}", "storage": "foo.{bar}"},
				map[string]any{"request": "one.{bar}", "storage": "foo.{bar}.one"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "all", map[string]any{
		// should remove only the "one" path
		"a": map[string]any{
			"one": "value",
			"two": "other",
		},
		// the nested value should be removed, removing its parent as well
		"b": map[string]any{
			"one": "value",
		},
		// should be untouched (no "one" path)
		"c": map[string]any{
			"two": "value",
		},
	}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(databag, "one", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(databag, "all", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"a": map[string]any{
			"two": "other",
		},
		"c": map[string]any{
			"two": "value",
		},
	})
}

func (s *viewSuite) TestIndexPlaceholders(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "b[{n}]"},
				map[string]any{"request": "a[{n}].c", "storage": "b[{n}].c"},
				map[string]any{"request": "a[{n}][{m}]", "storage": "b[{m}][{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	c.Assert(schema, NotNil)
}

func (s *viewSuite) TestGetValuesThroughPaths(c *C) {
	type testcase struct {
		path     string
		suffix   string
		value    any
		expected map[string]any
		err      string
	}

	tcs := []testcase{
		{
			path:     "foo.bar",
			value:    "value",
			expected: map[string]any{"foo.bar": "value"},
		},
		{
			path:     "foo.{bar}",
			suffix:   "{bar}",
			value:    map[string]any{"a": "value", "b": "other"},
			expected: map[string]any{"foo.a": "value", "foo.b": "other"},
		},
		{
			path:     "foo.{bar}[.kind={kind}].{bar}[.label={label}]",
			suffix:   "{bar}",
			value:    map[string]any{"a": "value"},
			expected: map[string]any{"foo.a[.kind={kind}].a[.label={label}]": "value"},
		},
		{
			path:     "foo[{n}][.kind={kind}]",
			suffix:   "entries[{n}]",
			value:    map[string]any{"entries": []any{"value"}},
			expected: map[string]any{"foo[0][.kind={kind}]": "value"},
		},
		{
			path:   "foo.{bar}.baz",
			suffix: "{bar}.baz",
			value: map[string]any{
				"a": map[string]any{"baz": "value"},
				"b": map[string]any{"baz": "other"},
			},
			expected: map[string]any{"foo.a.baz": "value", "foo.b.baz": "other"},
		},
		{
			path:   "foo.{bar}.{baz}.last",
			suffix: "{bar}.{baz}",
			value: map[string]any{
				"a": map[string]any{"b": "value"},
				"c": map[string]any{"d": "other"},
			},
			expected: map[string]any{"foo.a.b.last": "value", "foo.c.d.last": "other"},
		},

		{
			path:   "foo.{bar}",
			suffix: "{bar}.baz",
			value: map[string]any{
				"a": map[string]any{"baz": "value", "ignore": 1},
				"b": map[string]any{"baz": "other", "ignore": 1},
			},
			expected: map[string]any{"foo.a": "value", "foo.b": "other"},
		},
		{
			path:   "foo.{bar}",
			suffix: "{bar}",
			value:  "a",
			err:    "expected map for unmatched request parts but got string",
		},
		{
			path:   "foo.{bar}",
			suffix: "{bar}.baz",
			value: map[string]any{
				"a": map[string]any{"notbaz": 1},
				"b": map[string]any{"notbaz": 1},
			},
			// no candidate has data for the remaining suffix so each one maps to
			// a removal at the corresponding path
			expected: map[string]any{"foo.a": nil, "foo.b": nil},
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("failed test number %d", i+1)
		opts := confdb.ParseOptions{AllowPlaceholders: true}
		suffix, err := confdb.ParsePathIntoAccessors(tc.suffix, opts)
		c.Assert(err, IsNil)

		path, err := confdb.ParsePathIntoAccessors(tc.path, opts)
		c.Assert(err, IsNil)

		pathValuePairs, err := confdb.GetValuesThroughPaths(path, suffix, tc.value)

		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err, cmt)
			c.Check(pathValuePairs, IsNil, cmt)
		} else {
			pathsToValues := confdb.PathValuePairsIntoMap(pathValuePairs)
			c.Check(err, IsNil, cmt)
			c.Check(pathsToValues, DeepEquals, tc.expected, cmt)
		}
	}
}

func (s *viewSuite) TestViewSetErrorIfValueContainsUnusedParts(c *C) {
	type testcase struct {
		request string
		value   any
		err     string
	}

	tcs := []testcase{
		{
			request: "a",
			value: map[string]any{
				"b": map[string]any{"d": "value", "u": 1},
			},
			err: `cannot set "a" through confdb view acc/confdb/foo: value contains unused data: map[b:map[u:1]]`,
		},
		{
			request: "a",
			value: map[string]any{
				"b": map[string]any{"d": "value", "u": 1},
				"c": map[string]any{"d": "value"},
			},
			err: `cannot set "a" through confdb view acc/confdb/foo: value contains unused data: map[b:map[u:1]]`,
		},
		{
			request: "b",
			value: map[string]any{
				"e": []any{"a"},
				"f": 1,
			},
			err: `cannot set "b" through confdb view acc/confdb/foo: value contains unused data: map[e:[a]]`,
		},
		{
			request: "c",
			value: map[string]any{
				"d": map[string]any{
					"e": map[string]any{
						"f": "value",
					},
					"f": 1,
				},
			},
			err: `cannot set "c" through confdb view acc/confdb/foo: value contains unused data: map[d:map[f:1]]`,
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("failed test number %d", i+1)
		databag := confdb.NewJSONDatabag()
		schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"rules": []any{
					map[string]any{"request": "a.{x}.d", "storage": "a.{x}"},
					map[string]any{"request": "c.d.e.f", "storage": "d"},
					map[string]any{"request": "b.f", "storage": "b.f"},
				},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, IsNil)

		view := schema.View("foo")
		c.Assert(view, NotNil)

		err = view.Set(databag, tc.request, tc.value, nil)
		if tc.err != "" {
			c.Check(err.Error(), Equals, tc.err, cmt)
		} else {
			c.Check(err, IsNil, cmt)
		}
	}
}

func (s *viewSuite) TestSetPathChecksValueCoveredByMultipleBranches(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.bar", "storage": "foo.bar"},
				map[string]any{"request": "foo.bar.baz", "storage": "foo.bar.baz"},
				map[string]any{"request": "foo.other", "storage": "foo.other"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	bag := confdb.NewJSONDatabag()
	err = view.Set(bag, "foo", map[string]any{
		"bar":   map[string]any{"baz": "value"},
		"other": "value",
	}, nil)
	c.Assert(err, IsNil)
}

func (*viewSuite) TestViewSummaryWrongType(c *C) {
	for _, val := range []any{
		1,
		true,
		[]any{"foo"},
		map[string]any{"foo": "bar"},
	} {
		schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"summary": val,
				"rules": []any{
					map[string]any{"request": "foo", "storage": "foo"},
				},
			},
		}, nil)
		c.Check(err.Error(), Equals, fmt.Sprintf(`cannot define view "foo": view summary must be a string but got %T`, val))
		c.Check(schema, IsNil)
	}
}

func (*viewSuite) TestViewSummary(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"summary": "some summary of the view",
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	c.Assert(schema, NotNil)
}

func (s *viewSuite) TestGetEntireView(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.{bar}", "storage": "foo-path.{bar}"},
				map[string]any{"request": "abc", "storage": "abc-path"},
				map[string]any{"request": "write-only", "storage": "write-only", "access": "write"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": "value",
		"baz": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "abc", "cba", nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "write-only", "value", nil)
	c.Assert(err, IsNil)

	result, err := view.Get(databag, "", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)

	c.Assert(result, DeepEquals, map[string]any{
		"foo": map[string]any{
			"bar": "value",
			"baz": "other",
		},
		"abc": "cba",
	})
}

func (*viewSuite) TestViewContentRule(c *C) {
	views := map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "a",
					"storage": "c",
					"content": []any{
						map[string]any{
							"request": "b",
							"storage": "d",
						},
					},
				},
			},
		},
	}

	schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	err = databag.Set(parsePath(c, "c.d"), "value")
	c.Assert(err, IsNil)

	view := schema.View("bar")
	val, err := view.Get(databag, "a.b", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "value")

	err = view.Set(databag, "a.b", "other", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(databag, "a.b", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "other")
}

func (*viewSuite) TestContentInheritsAccess(c *C) {
	for _, t := range []struct {
		access string
		getErr string
		setErr string
	}{
		{
			access: "read-write",
		},
		{
			// defaults to "read-write"
			access: "",
		},
		{
			access: "read",
			// non-access control error, access ok
			getErr: `cannot get "foo.bar" through acc/confdb/foo: no data`,
			setErr: `cannot set "foo.bar" through acc/confdb/foo: no matching rule`,
		},
		{
			access: "write",
			getErr: `cannot get "foo.bar" through acc/confdb/foo: no matching rule`,
		},
	} {
		cmt := Commentf("sub-test with %q access failed", t.access)
		databag := confdb.NewJSONDatabag()
		schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"rules": []any{
					map[string]any{
						"request": "foo",
						"storage": "foo",
						"access":  t.access,
						"content": []any{
							map[string]any{
								"storage": "bar",
							}}},
				},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, IsNil)

		view := schema.View("foo")
		err = view.Set(databag, "foo.bar", "thing", nil)
		if t.setErr != "" {
			c.Assert(err, NotNil)
			c.Assert(err.Error(), Equals, t.setErr, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}

		_, err = view.Get(databag, "foo.bar", nil, confdb.AdminAccess)
		if t.getErr != "" {
			c.Assert(err, NotNil)
			c.Assert(err.Error(), Equals, t.getErr, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}
	}
}

func (*viewSuite) TestInheritedAccessInSeveralNestedContents(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{
					"storage": "foo",
					"access":  "read",
					"content": []any{
						map[string]any{
							"storage": "bar",
							"content": []any{
								map[string]any{
									"storage": "baz",
								}}}}}}},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	err = databag.Set(parsePath(c, "foo.bar.baz"), "abc")
	c.Assert(err, IsNil)

	view := schema.View("foo")
	val, err := view.Get(databag, "foo.bar.baz", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "abc")

	err = view.Set(databag, "foo.bar.baz", "abc", nil)
	c.Assert(err, ErrorMatches, `cannot set "foo.bar.baz" through acc/confdb/foo: no matching rule`)
}

func (*viewSuite) TestContentForbidsOverridingAccess(c *C) {
	for _, acc := range []string{"", "read-write", "read", "write"} {
		_, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"rules": []any{
					map[string]any{
						"request": "foo",
						"storage": "foo",
						"access":  acc,
						"content": []any{
							map[string]any{
								"storage": "bar",
								"access":  "read",
							}}},
				},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, ErrorMatches, `cannot define view "foo": cannot override "access" in nested "content" rule: "content" rules inherit parent "access"`)
	}
}

func (*viewSuite) TestViewInvalidContentRules(c *C) {
	type testcase struct {
		content any
		err     string
	}

	tcs := []testcase{
		{
			content: []any{},
			err:     `.*"content" must be a non-empty list`,
		},
		{
			content: map[string]any{},
			err:     `.*"content" must be a non-empty list`,
		},
		{
			content: []any{map[string]any{"request": "a"}},
			err:     `.*view rules must have a "storage" field`,
		},
	}

	for _, tc := range tcs {
		rules := map[string]any{
			"bar": map[string]any{
				"rules": []any{
					map[string]any{
						"request": "a",
						"storage": "c",
						"content": tc.content,
					},
				},
			},
		}

		_, err := confdb.NewSchema("acc", "foo", rules, confdb.NewJSONSchema())
		c.Assert(err, ErrorMatches, tc.err)
	}
}

func (*viewSuite) TestViewSeveralNestedContentRules(c *C) {
	rules := map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "a",
					"storage": "a",
					"content": []any{
						map[string]any{
							"request": "b.c",
							"storage": "b.c",
							"content": []any{
								map[string]any{
									"request": "d",
									"storage": "d",
								},
							},
						},
					},
				},
			},
		},
	}

	schema, err := confdb.NewSchema("acc", "foo", rules, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	view := schema.View("bar")
	err = view.Set(databag, "a.b.c.d", "value", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(databag, "a.b.c.d", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "value")
}

func (*viewSuite) TestSetValidateValue(c *C) {
	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "foo",
					"storage": "foo",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	view := schema.View("bar")

	type testcase struct {
		value any
		error string
	}

	tcs := []testcase{
		{
			value: map[string]any{"-foo": 2},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "-foo" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{"foo--bar": 2},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "foo--bar" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{"foo-": 2},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "foo-" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{"foo": map[string]any{"-bar": 2}},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "-bar" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{"foo": map[string]any{"bar": map[string]any{"baz-": 2}}},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "baz-" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: []any{map[string]any{"foo": 2}, map[string]any{"bar-": 2}},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "bar-" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: []any{"ok", map[string]any{"bar-": 2}},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "bar-" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{"foo": nil, "bar": map[string]any{"-baz": 2}},
			error: `cannot set "foo" through confdb view acc/foo/bar: key "-baz" doesn't conform to required format: ^[a-z](?:-?[a-z0-9])*$`,
		},
		{
			value: map[string]any{},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set empty container: must contain at least one scalar`,
		},
		{
			value: []any{},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set empty container: must contain at least one scalar`,
		},
		{
			value: map[string]any{"foo": []any{map[string]any{}}, "bar": map[string]any{"baz": []any{}}},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set empty container: must contain at least one scalar`,
		},
		{
			value: map[string]any{"foo": []any{map[string]any{"bar": nil}}, "bar": map[string]any{"baz": []any{}}},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set empty container: must contain at least one scalar`,
		},
		{
			value: []any{nil},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set null value in list`,
		},
		{
			value: []any{"value", nil},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set null value in list`,
		},
		{
			value: map[string]any{"foo": []any{nil}},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set null value in list`,
		},
		{
			value: []any{[]any{nil}},
			error: `cannot set "foo" through confdb view acc/foo/bar: cannot set null value in list`,
		},
		{
			// having a nil value counts because it may be used to unset that path
			value: map[string]any{"foo": []any{map[string]any{"bar": nil}}, "bar": map[string]any{"baz": []any{"foo"}}},
		},
	}

	for _, tc := range tcs {
		cmt := Commentf("expected invalid key err for value: %v", tc.value)
		err = view.Set(databag, "foo", tc.value, nil)
		if tc.error != "" {
			c.Assert(err, NotNil, cmt)
			c.Assert(err.Error(), Equals, tc.error, cmt)
		} else {
			c.Assert(err, IsNil)
		}
	}
}

func (s *viewSuite) TestSetUsingMapWithNilValuesAtLeaves(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
				map[string]any{"request": "foo.a", "storage": "foo.a"},
				map[string]any{"request": "foo.b", "storage": "foo.b"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": "value",
		"b": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": nil,
		"b": nil,
	}, nil)
	c.Assert(err, IsNil)

	// the leaves are removed and the empty container left behind is removed
	// after all the writes
	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(value, IsNil)
}

func (s *viewSuite) TestSetWithMultiplePathsNestedAtLeaves(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo.a", "storage": "foo.a"},
				map[string]any{"request": "foo.b", "storage": "foo.b"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": map[string]any{
			"c": "value",
			"d": "other",
		},
		"b": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": map[string]any{
			"d": nil,
		},
		"b": nil,
	}, nil)
	c.Assert(err, IsNil)

	// a is emptied by the write and both it and the now empty foo are removed
	// after all the writes
	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(value, IsNil)
}

func (s *viewSuite) TestSetWithNilAndNonNilLeaves(c *C) {
	databag := confdb.NewJSONDatabag()
	schema, err := confdb.NewSchema("acc", "db", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo", "storage": "foo"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	view := schema.View("foo")
	c.Assert(view, NotNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": "value",
		"b": "other",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "foo", map[string]any{
		"a": nil,
		"c": "value",
	}, nil)
	c.Assert(err, IsNil)

	value, err := view.Get(databag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	// nil values aren't stored but non-nil values are
	c.Assert(value, DeepEquals, map[string]any{
		"c": "value",
	})
}

func (*viewSuite) TestSetEnforcesNestednessLimit(c *C) {
	restore := confdb.MockMaxValueDepth(2)
	defer restore()

	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"bar": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "foo",
					"storage": "foo",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	databag := confdb.NewJSONDatabag()
	view := schema.View("bar")

	err = view.Set(databag, "foo", map[string]any{
		"bar": "baz",
	}, nil)
	c.Assert(err, IsNil)

	err = view.Set(databag, "foo", map[string]any{
		"bar": map[string]any{
			"baz": "value",
		},
	}, nil)
	c.Assert(err, ErrorMatches, `cannot set "foo" through confdb view acc/foo/bar: value cannot have more than 2 nested levels`)
}

func (*viewSuite) TestGetAffectedViews(c *C) {
	type testcase struct {
		views    map[string]any
		affected []string
		modified string
	}

	tcs := []testcase{
		{
			// same path
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a"},
					},
				},
			},
			affected: []string{"view-1"},
			modified: "a",
		},
		{
			// view path is more specific
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a.b"},
					},
				},
			},
			affected: []string{"view-1"},
			modified: "a",
		},
		{
			// view path is more generic
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a"},
					},
				},
			},
			affected: []string{"view-1"},
			modified: "a.b",
		},
		{
			// unrelated
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a"},
					},
				},
			},
			modified: "b",
		},
		{
			// partially shared path but diverges at the end
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a.b"},
					},
				},
			},
			modified: "a.c",
		},
		{
			// view path contains placeholder
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.{x}", "storage": "a.{x}.c"},
					},
				},
			},
			affected: []string{"view-1"},
			modified: "a.b",
		},
		{
			// view path ends in placeholder
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.{x}", "storage": "a.{x}"},
					},
				},
			},
			affected: []string{"view-1"},
			modified: "a.b",
		},
		{
			// path has placeholder but diverges after
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "a.{x}", "storage": "a.{x}.b"},
					},
				},
			},
			modified: "a.b.c",
		},
		{
			// several affected views
			views: map[string]any{
				"view-1": map[string]any{
					"rules": []any{
						map[string]any{"request": "d", "storage": "d"},
					},
				},
				"view-2": map[string]any{
					"rules": []any{
						map[string]any{"request": "{x}.b", "storage": "{x}.b"},
						map[string]any{"request": "{x}.c", "storage": "{x}.c"},
					},
				},
				"view-3": map[string]any{
					"rules": []any{
						map[string]any{"request": "a", "storage": "a"},
					},
				},
			},
			affected: []string{"view-2", "view-3"},
			modified: "a.b",
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("test %d out of %d failed (1-indexed)", (i + 1), len(tcs))
		schema, err := confdb.NewSchema("acc", "db", tc.views, confdb.NewJSONSchema())
		c.Assert(err, IsNil, cmt)

		modified := parsePath(c, tc.modified)
		affectedViews := schema.GetViewsAffectedByPath(modified)
		c.Assert(affectedViews, HasLen, len(tc.affected), cmt)

		viewNames := make([]string, 0, len(affectedViews))
		for _, v := range affectedViews {
			viewNames = append(viewNames, v.Name)
		}
		c.Assert(viewNames, testutil.DeepUnsortedMatches, tc.affected, cmt)
	}
}

func (*viewSuite) TestCheckReadEphemeralAccess(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"bar": {
					"schema": {
						"baz": "string",
						"eph": {
							"type": "string",
							"ephemeral": true
						}
					}
				}
			}
		}
	}
}`)
	storageSchema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{"storage": "foo.bar.{nested}"},
				map[string]any{
					"request": "a.b",
					"storage": "foo.bar",
				},
			},
		},
	}, storageSchema)
	c.Assert(err, IsNil)

	type testcase struct {
		requests    []string
		constraints map[string]any
		ephemeral   bool
		err         string
	}

	tcs := []testcase{
		{
			requests:  []string{"foo.bar.eph"},
			ephemeral: true,
		},
		{
			requests:  []string{"foo.bar"},
			ephemeral: true,
		},
		{
			requests:  []string{"foo.bar.baz"},
			ephemeral: false,
		},
		{
			requests:  []string{"a.b"},
			ephemeral: true,
		},
		{
			// matches all
			ephemeral: true,
		},
		{
			// partial matches are ok
			requests:  []string{"non.existent", "foo"},
			ephemeral: true,
		},
		{
			requests: []string{"non.existent"},
			err:      `cannot get "non\.existent" through acc/foo/my-view: no matching rule`,
		},
		{
			requests: []string{"abc[12]", "mk"},
			err:      `cannot get "abc\[12\]", "mk" through acc/foo/my-view: no matching rule`,
		},
		{
			requests:    []string{"foo.bar"},
			constraints: map[string]any{"nested": "baz"},
			ephemeral:   false,
		},
		{
			requests:    []string{"foo.bar"},
			constraints: map[string]any{"nested": "eph"},
			ephemeral:   true,
		},
	}

	v := schema.View("my-view")
	for i, tc := range tcs {
		cmt := Commentf("failed test number %d/%d", i+1, len(tcs))
		eph, err := v.ReadAffectsEphemeral(tc.requests, tc.constraints)
		if tc.err != "" {
			c.Assert(err, ErrorMatches, tc.err, cmt)
			c.Assert(eph, Equals, false, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
			c.Assert(eph, Equals, tc.ephemeral, cmt)
		}
	}
}

func (*viewSuite) TestCheckWriteEphemeralAccess(c *C) {
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"bar": {
					"schema": {
						"baz": "string",
						"eph": {
							"type": "string",
							"ephemeral": true
						}
					}
				}
			}
		}
	}
}`)
	storageSchema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)

	schema, err := confdb.NewSchema("acc", "foo", map[string]any{
		"my-view": map[string]any{
			"rules": []any{
				map[string]any{
					"storage": "foo.bar",
					"content": []any{
						map[string]any{"storage": "baz"},
						map[string]any{"storage": "eph"},
					},
				},
				map[string]any{
					"request": "a.b",
					"storage": "foo.bar",
				},
			},
		},
	}, storageSchema)
	c.Assert(err, IsNil)

	type testcase struct {
		requests  []string
		ephemeral bool
		err       string
	}

	tcs := []testcase{
		{
			requests:  []string{"foo.bar.eph"},
			ephemeral: true,
		},
		{
			requests:  []string{"foo.bar"},
			ephemeral: true,
		},
		{
			requests:  []string{"foo.bar.baz"},
			ephemeral: false,
		},
		{
			// WriteAffects already takes a storage path
			requests: []string{"a.b"},
			err:      `cannot check if write affects ephemeral data: cannot use "a" as key in map`,
		},
	}

	v := schema.View("my-view")
	for i, tc := range tcs {
		cmt := Commentf("failed test number %d", i+1)
		var paths [][]confdb.Accessor
		for _, req := range tc.requests {
			path, err := confdb.ParsePathIntoAccessors(req, confdb.ParseOptions{})
			c.Assert(err, IsNil)
			paths = append(paths, path)
		}

		eph, err := v.WriteAffectsEphemeral(paths)
		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err, cmt)
		} else {
			c.Check(eph, Equals, tc.ephemeral, cmt)
		}
	}
}

func (*viewSuite) TestViewPathsCannotHaveIndexLiteral(c *C) {
	tcs := []struct {
		rule  map[string]any
		error string
	}{
		{
			rule:  map[string]any{"request": "a[0]", "storage": "foo"},
			error: `cannot define view "foo": invalid request "a[0]": invalid subkey "[0]": view paths cannot have literal indexes (only index placeholders)`,
		},
		{
			rule:  map[string]any{"request": "foo", "storage": "a[0]"},
			error: `cannot define view "foo": invalid storage "a[0]": invalid subkey "[0]": view paths cannot have literal indexes (only index placeholders)`,
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("sub-test %d/%d failed", i+1, len(tcs))

		_, err := confdb.NewSchema("acc", "confdb", map[string]any{
			"foo": map[string]any{
				"rules": []any{tc.rule},
			},
		}, confdb.NewJSONSchema())
		c.Assert(err, NotNil, cmt)
		c.Assert(err.Error(), Equals, tc.error, cmt)
	}
}

func (*viewSuite) TestGetListPlaceholder(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}].bar", "storage": "a[{n}].bar"},
				map[string]any{"request": "b[{n}][{m}].baz", "storage": "b[{n}][{m}].baz"},
				map[string]any{"request": "nested[{n}]", "storage": "b[{n}]"},
				map[string]any{"request": "c[{n}].baz", "storage": "c[{n}].baz"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "a"), []any{map[string]any{"bar": 1337}})
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "b"), []any{[]any{map[string]any{"baz": 1}}, []any{map[string]any{"baz": 999}}})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	val, err := view.Get(bag, "a[0].bar", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, float64(1337))

	val, err = view.Get(bag, "b[1][0].baz", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, float64(999))

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{map[string]any{"bar": float64(1337)}})

	val, err = view.Get(bag, "b", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{
		[]any{map[string]any{"baz": float64(1)}},
		[]any{map[string]any{"baz": float64(999)}},
	})

	// path with placeholder ending at list
	val, err = view.Get(bag, "nested", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{
		[]any{map[string]any{"baz": float64(1)}},
		[]any{map[string]any{"baz": float64(999)}},
	})

	// read ending at path with two values (one container and one non-container)
	// to test merging of final results
	err = bag.Set(parsePath(c, "c"), []any{map[string]any{"baz": 1}, 999})
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "c", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{map[string]any{"baz": float64(1)}})
}

func (*viewSuite) TestGetListPlaceholderValueNotFound(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "c[{n}].baz", "storage": "c[{n}].baz"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()

	// value doesn't include path ending in ".baz"
	err = bag.Set(parsePath(c, "c"), []any{map[string]any{"bar": 1}, 999})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	_, err = view.Get(bag, "c", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	// path goes beyond stored list
	_, err = view.Get(bag, "c[2]", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (*viewSuite) TestGetListUnevenListMerge(c *C) {
	// check that reading lists with values missing in early positions preserves
	// the position of later elements when merging the results
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "items[{n}]",
					"storage": "items[{n}]",
					"content": []any{
						map[string]any{"storage": "name"},
						map[string]any{"storage": "other"},
					},
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), []any{
		map[string]any{"name": "first"},
		map[string]any{"name": "second", "other": "value"},
	})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	val, err := view.Get(bag, "items", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{
		map[string]any{"name": "first"},
		map[string]any{"name": "second", "other": "value"},
	})
}

func (*viewSuite) TestDetectViewRulesExpectDifferentTypes(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				// we shouldn't allow contradictory schemas like this but for now ensure
				// we handle this gracefully
				map[string]any{"request": "a.b", "storage": "a.b"},
				map[string]any{"request": "a[{n}]", "storage": "a[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "a.b", "bar", nil)
	c.Assert(err, IsNil)

	// check that both Get and Set handle a path/container mismatch gracefully if
	// the container is a map
	_, err = view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot use "\[0\]" to access map at path "a"`)

	err = view.Set(bag, "a[0]", "foo", nil)
	c.Assert(err, ErrorMatches, `cannot use "\[0\]" to access map at path "a"`)

	err = view.Unset(bag, "a[0]", nil)
	c.Assert(err, ErrorMatches, `cannot use "\[0\]" to access map at path "a"`)

	err = bag.Unset(parsePath(c, "a"))
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "a"), []any{"foo", "bar"})
	c.Assert(err, IsNil)

	// check that both Get and Set handle a path/container mismatch gracefully if
	// the container is a list
	_, err = view.Get(bag, "a.b", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot use "b" to index list at path "a"`)

	err = view.Set(bag, "a.b", "foo", nil)
	c.Assert(err, ErrorMatches, `cannot use "b" to index list at path "a"`)

	err = view.Unset(bag, "a.b", nil)
	c.Assert(err, ErrorMatches, `cannot use "b" to index list at path "a"`)
}

func (*viewSuite) TestSetListSetsOrAppends(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "a[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = view.Set(bag, "a[0]", "foo", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, "foo")

	// can overwrite
	err = view.Set(bag, "a[0]", "bar", nil)
	c.Assert(err, IsNil)
	val, err = view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, "bar")

	// can append
	err = view.Set(bag, "a[1]", "baz", nil)
	c.Assert(err, IsNil)
	val, err = view.Get(bag, "a[1]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, "baz")

	// cannot append if index is not next one
	err = view.Set(bag, "a[9]", "foo", nil)
	c.Assert(err, ErrorMatches, `cannot access "a\[9\]": list has length 2`)
}

func (*viewSuite) TestSetListNested(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "a[{n}]"},
				map[string]any{"request": "a[{n}][{m}]", "storage": "a[{n}][{m}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	// set nested list
	err = view.Set(bag, "a[0][0]", "foo", nil)
	c.Assert(err, IsNil)

	// append in nested list
	err = view.Set(bag, "a[0][1]", "bar", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{[]any{"foo", "bar"}})
}

func (*viewSuite) TestSetListPlaceholder(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "a[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	// can set entire list
	err = view.Set(bag, "a", []any{"foo"}, nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, "foo")

	err = view.Set(bag, "a[0]", "bar", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, "bar")

	// reset databag and set value that makes placeholder be extended into several values
	err = bag.Unset(parsePath(c, "a"))
	c.Assert(err, IsNil)

	err = view.Set(bag, "a", []any{"foo", "bar"}, nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{"foo", "bar"})

	// can overwrite list element with nested value
	err = view.Set(bag, "a[0]", map[string]any{"a": "b"}, nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a[0]", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{"a": "b"})

	err = view.Set(bag, "a[1]", map[string]any{"c": "d"}, nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{
		map[string]any{"a": "b"},
		map[string]any{"c": "d"},
	})
}

func (*viewSuite) TestSetPartialSetRemovesFirstItem(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "users[{n}].age", "storage": "users[{n}].age"},
				map[string]any{"request": "users[{n}].name", "storage": "users[{n}].name"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "users"), []any{
		map[string]any{"age": 30},
		map[string]any{"age": 40, "name": "bob"},
	})
	c.Assert(err, IsNil)

	view := schema.View("foo")

	// this tests that the missing age field doesn't cause the entire list item
	// to be removed prematurely, as that would shift the following writes
	err = view.Set(bag, "users", []any{map[string]any{"name": "carol"}, map[string]any{"name": "david", "age": 45}}, nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "users", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{
		map[string]any{"name": "carol"},
		map[string]any{"age": float64(45), "name": "david"},
	})
}

func (*viewSuite) TestSplitListCase(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "users[{n}].age", "storage": "ages[{n}]"},
				map[string]any{"request": "users[{n}].name", "storage": "names[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "ages"), []any{30, 40})
	c.Assert(err, IsNil)
	err = bag.Set(parsePath(c, "names"), []any{"alice", "bob"})
	c.Assert(err, IsNil)

	// TODO: this testcase shows an issue with assembling lists from multiple
	// sources. The way the schema is split means that the Set doesn't actually
	// mean what we think it does and the result of a Get looks unexpected.
	view := schema.View("foo")
	err = view.Set(bag, "users", []any{
		map[string]any{"age": 31},
		map[string]any{"age": 41, "name": "david"},
	}, nil)
	c.Assert(err, IsNil)

	ages, err := bag.Get(parsePath(c, "ages"), nil)
	c.Assert(err, IsNil)
	c.Assert(ages, DeepEquals, []any{float64(31), float64(41)})

	names, err := bag.Get(parsePath(c, "names"), nil)
	c.Assert(err, IsNil)
	c.Assert(names, DeepEquals, []any{"bob", "david"})

	users, err := view.Get(bag, "users", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(users, DeepEquals, []any{
		// clearly not what the Set() intended but forced by the split list
		map[string]any{"age": float64(31), "name": "bob"},
		map[string]any{"name": "david", "age": float64(41)},
	})
}

func (*viewSuite) TestListMerge(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a", "storage": "a"},
				map[string]any{"request": "a[{n}]", "storage": "b[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "a", []any{"foo", "bar"}, nil)
	c.Assert(err, IsNil)

	err = view.Set(bag, "a[2]", "baz", nil)
	c.Assert(err, IsNil)

	res, err := view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(res, DeepEquals, []any{"foo", "bar", "baz"})
}

func (*viewSuite) TestUnsetList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "a[{n}]"},
				map[string]any{"request": "b[{n}].c", "storage": "b[{n}].c"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "a", []any{"foo", "bar", "baz"}, nil)
	c.Assert(err, IsNil)

	// unset middle element
	err = view.Unset(bag, "a[1]", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{"foo", "baz"})

	// unset the rest
	err = view.Unset(bag, "a", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Check(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(val, IsNil)

	// check matching on a prefix unsets every list element
	err = view.Set(bag, "b", []any{map[string]any{"c": "foo"}, map[string]any{"c": "bar"}}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(bag, "b", nil)
	c.Assert(err, IsNil)

	_, err = view.Get(bag, "b", nil, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (*viewSuite) TestUnsetBeyondCurrentList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}].b", "storage": "a[{n}].b"},
				map[string]any{"request": "c[{n}]", "storage": "c[{n}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	for _, pref := range []string{"a", "c"} {
		err = view.Set(bag, pref, []any{map[string]any{"b": "foo"}, map[string]any{"b": "bar"}}, nil)
		c.Assert(err, IsNil)

		err = view.Unset(bag, pref+"[2]", nil)
		c.Assert(err, IsNil)

		val, err := view.Get(bag, pref, nil, confdb.AdminAccess)
		c.Assert(err, IsNil)
		c.Assert(val, DeepEquals, []any{map[string]any{"b": "foo"}, map[string]any{"b": "bar"}})
	}
}

func (*viewSuite) TestPartialUnsetNestedInList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}]", "storage": "a[{n}].a"},
				map[string]any{"request": "b[{n}]", "storage": "a[{n}].b"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "a", []any{map[string]any{"a": "foo"}, map[string]any{"a": "foo"}}, nil)
	c.Assert(err, IsNil)

	err = view.Set(bag, "b", []any{map[string]any{"b": "bar"}, map[string]any{"b": "bar"}}, nil)
	c.Assert(err, IsNil)

	err = view.Unset(bag, "a", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"b": []any{map[string]any{"b": "bar"}, map[string]any{"b": "bar"}},
	})
}

func (*viewSuite) TestUnsetNestedList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "a[{n}][{m}]", "storage": "a[{n}][{m}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "a", []any{[]any{"foo", "bar", "baz"}, []any{"a", "b"}}, nil)
	c.Assert(err, IsNil)

	// unset from 1st list
	err = view.Unset(bag, "a[0][1]", nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{[]any{"foo", "baz"}, []any{"a", "b"}})

	// unset from 2nd list
	err = view.Unset(bag, "a[1][0]", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{[]any{"foo", "baz"}, []any{"b"}})

	// unset entire nested list
	err = view.Unset(bag, "a[1]", nil)
	c.Assert(err, IsNil)

	val, err = view.Get(bag, "a", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{[]any{"foo", "baz"}})
}

func (*viewSuite) TestViewUnsetMapWithConstraints(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "items.{item}",
					"storage": "items.{item}[.kind={kind}]",
				},
				map[string]any{
					"request": "nested.{item}",
					"storage": "items.{item}[.kind={kind}].nested",
				},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "confdb", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	for _, t := range []struct {
		name        string
		request     string
		constraints map[string]any
		expected    map[string]any
	}{
		{
			name:        "remove whole entries matching the constraints",
			request:     "items",
			constraints: map[string]any{"kind": "remove"},
			expected: map[string]any{
				"second": map[string]any{"kind": "keep", "nested": "two", "keep-field": true},
			},
		},
		{
			name:        "remove only the nested fields of matching entries",
			request:     "nested",
			constraints: map[string]any{"kind": "remove"},
			expected: map[string]any{
				"first":  map[string]any{"kind": "remove", "keep-field": true},
				"second": map[string]any{"kind": "keep", "nested": "two", "keep-field": true},
				"third":  map[string]any{"kind": "remove", "keep-field": true},
			},
		},
		{
			name:        "remove a concrete matching entry keeping its siblings",
			request:     "items.first",
			constraints: map[string]any{"kind": "remove"},
			expected: map[string]any{
				"second": map[string]any{"kind": "keep", "nested": "two", "keep-field": true},
				"third":  map[string]any{"kind": "remove", "nested": "three", "keep-field": true},
			},
		},
		{
			name:        "keep a concrete entry not matching the constraints",
			request:     "items.second",
			constraints: map[string]any{"kind": "remove"},
			expected: map[string]any{
				"first":  map[string]any{"kind": "remove", "nested": "one", "keep-field": true},
				"second": map[string]any{"kind": "keep", "nested": "two", "keep-field": true},
				"third":  map[string]any{"kind": "remove", "nested": "three", "keep-field": true},
			},
		},
	} {
		cmt := Commentf("%s test", t.name)

		bag := confdb.NewJSONDatabag()
		err := bag.Set(parsePath(c, "items"), map[string]any{
			"first":  map[string]any{"kind": "remove", "nested": "one", "keep-field": true},
			"second": map[string]any{"kind": "keep", "nested": "two", "keep-field": true},
			"third":  map[string]any{"kind": "remove", "nested": "three", "keep-field": true},
		})
		c.Assert(err, IsNil)

		view := schema.View("foo")
		err = view.Unset(bag, t.request, t.constraints)
		c.Assert(err, IsNil, cmt)

		value, err := bag.Get(parsePath(c, "items"), nil)
		c.Assert(err, IsNil, cmt)
		c.Assert(value, DeepEquals, t.expected, cmt)
	}
}

func (*viewSuite) TestViewUnsetConstraintPreservesNonMatchingScalars(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "items.{item}",
					"storage": "items.{item}[.kind={kind}]",
				},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "confdb", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	before := map[string]any{
		"one": "scalar",
		"two": map[string]any{"kind": "blue"},
	}
	err = bag.Set(parsePath(c, "items"), before)
	c.Assert(err, IsNil)

	view := schema.View("foo")
	value, err := view.Get(bag, "items", map[string]any{"kind": "red"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{"one": "scalar"})

	err = view.Unset(bag, "items", map[string]any{"kind": "red"})
	c.Assert(err, IsNil)

	// neither entry has kind=red, so both must be preserved
	value, err = bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, before)
}

func (*viewSuite) TestViewUnsetListWithConstraints(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "items[{n}]",
					"storage": "items[{n}][.kind={kind}]",
				},
				map[string]any{
					"request": "values[{n}]",
					"storage": "items[{n}][.kind={kind}].value",
				},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "confdb", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	for _, t := range []struct {
		name        string
		request     string
		constraints map[string]any
		expected    []any
	}{
		{
			name:        "keep a specific list item that doesn't match the constraints",
			request:     "items[1]",
			constraints: map[string]any{"kind": "remove"},
			expected: []any{
				map[string]any{"kind": "remove", "value": "one", "keep-field": true},
				map[string]any{"kind": "keep", "value": "two", "keep-field": true},
				map[string]any{"kind": "remove", "value": "three", "keep-field": true},
			},
		},
		{
			name:        "remove a specific matching list item while keeping its neighbors",
			request:     "items[0]",
			constraints: map[string]any{"kind": "remove"},
			expected: []any{
				map[string]any{"kind": "keep", "value": "two", "keep-field": true},
				map[string]any{"kind": "remove", "value": "three", "keep-field": true},
			},
		},
		{
			name:        "remove all list items matching the constraints",
			request:     "items",
			constraints: map[string]any{"kind": "remove"},
			expected: []any{
				map[string]any{"kind": "keep", "value": "two", "keep-field": true},
			},
		},
		{
			name:        "remove only the nested fields of matching list items",
			request:     "values",
			constraints: map[string]any{"kind": "remove"},
			expected: []any{
				map[string]any{"kind": "remove", "keep-field": true},
				map[string]any{"kind": "keep", "value": "two", "keep-field": true},
				map[string]any{"kind": "remove", "keep-field": true},
			},
		},
	} {
		cmt := Commentf("%s test", t.name)

		bag := confdb.NewJSONDatabag()
		err := bag.Set(parsePath(c, "items"), []any{
			map[string]any{"kind": "remove", "value": "one", "keep-field": true},
			map[string]any{"kind": "keep", "value": "two", "keep-field": true},
			map[string]any{"kind": "remove", "value": "three", "keep-field": true},
		})
		c.Assert(err, IsNil)

		view := schema.View("foo")
		err = view.Unset(bag, t.request, t.constraints)
		c.Assert(err, IsNil, cmt)

		value, err := bag.Get(parsePath(c, "items"), nil)
		c.Assert(err, IsNil, cmt)
		c.Assert(value, DeepEquals, t.expected, cmt)
	}
}

func (*viewSuite) TestJSONDatabagResolve(c *C) {
	bag := confdb.NewJSONDatabag()
	err := bag.Set(parsePath(c, "items"), map[string]any{
		"first":  map[string]any{"kind": "remove", "value": "one"},
		"second": map[string]any{"kind": "keep", "value": "two"},
		"third":  map[string]any{"kind": "remove", "value": "three"},
	})
	c.Assert(err, IsNil)
	err = bag.Set(parsePath(c, "groups"), []any{
		map[string]any{"items": []map[string]any{{"kind": "remove"}, {"kind": "keep"}, {"kind": "remove"}}},
		map[string]any{"items": []map[string]any{{"kind": "keep"}, {"kind": "remove"}, {"kind": "keep"}, {"kind": "remove"}}},
	})
	c.Assert(err, IsNil)

	before, err := bag.Data()
	c.Assert(err, IsNil)

	for _, t := range []struct {
		name        string
		path        string
		constraints map[string]any
		expected    []string
		write       bool
	}{
		{
			name:        "map placeholder and field filter",
			path:        "items.{item}[.kind={kind}].value",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{"items.first.value", "items.third.value"},
		},
		{
			name:        "whole matching entries",
			path:        "items.{item}[.kind={kind}]",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{"items.first", "items.third"},
		},
		{
			name:        "key placeholder constraint",
			path:        "items.{item}[.kind={kind}].value",
			constraints: map[string]any{"item": "third", "kind": "remove"},
			expected:    []string{"items.third.value"},
		},
		{
			name:        "literal accessor with field filter",
			path:        "items.second[.kind={kind}].value",
			constraints: map[string]any{"kind": "keep"},
			expected:    []string{"items.second.value"},
		},
		{
			name:        "missing literal path",
			path:        "items.missing[.kind={kind}].value",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{},
		},
		{
			name:        "missing terminal field after matching filter",
			write:       true,
			path:        "items.{item}[.kind={kind}].missing",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{"items.first.missing", "items.third.missing"},
		},
		{
			name:        "missing literal field with unsupplied filter",
			write:       true,
			path:        "items.{item}[.kind={kind}].details[.label={label}].name",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{"items.first.details.name", "items.third.details.name"},
		},
		{
			name:        "missing intermediate field before supplied filter",
			write:       true,
			path:        "items.{item}[.kind={kind}].details.sub[.label={label}].name",
			constraints: map[string]any{"kind": "remove", "label": "managed"},
			expected:    []string{},
		},

		{
			name:        "list write checks descendant filters",
			write:       true,
			path:        "groups[{group}].items[1][.kind={kind}].missing",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{"groups[1]"},
		},

		{
			name:        "literal intermediate list index",
			path:        "groups[1].items[{item}][.kind={kind}]",
			constraints: map[string]any{"kind": "remove"},
			expected: []string{
				"groups[1].items[1]",
				"groups[1].items[3]",
			},
		},
		{
			name:        "out of range intermediate list index",
			path:        "groups[2].items[{item}][.kind={kind}]",
			constraints: map[string]any{"kind": "remove"},
			expected:    []string{},
		},
	} {
		cmt := Commentf("%s test", t.name)
		resolve := bag.ResolveRemoval
		if t.write {
			resolve = bag.ResolveWrite
		}
		resolved, err := resolve(parsePath(c, t.path), t.constraints)
		c.Assert(err, IsNil, cmt)
		c.Check(joinPaths(resolved), testutil.DeepUnsortedMatches, t.expected, cmt)

		for _, path := range resolved {
			for _, acc := range path {
				c.Assert(acc.FieldFilters(), HasLen, 0, cmt)
			}
		}
	}

	after, err := bag.Data()
	c.Assert(err, IsNil)
	c.Assert(after, DeepEquals, before)
}

func (*viewSuite) TestJSONDatabagResolveSkipsNonContainerPlaceholderCandidates(c *C) {
	for _, t := range []struct {
		name     string
		value    any
		path     string
		expected string
	}{
		{
			name: "map placeholder",
			value: map[string]any{
				"scalar":    "value",
				"container": map[string]any{"details": map[string]any{"kind": "remove"}},
			},
			path:     "items.{item}.details[.kind={kind}]",
			expected: "items.container.details",
		},
		{
			name: "list placeholder",
			value: []any{
				"value",
				map[string]any{"details": map[string]any{"kind": "remove"}},
			},
			path:     "items[{item}].details[.kind={kind}]",
			expected: "items[1].details",
		},
	} {
		cmt := Commentf("%s test", t.name)
		bag := confdb.NewJSONDatabag()
		err := bag.Set(parsePath(c, "items"), t.value)
		c.Assert(err, IsNil, cmt)

		resolved, err := bag.ResolveRemoval(parsePath(c, t.path), map[string]any{"kind": "remove"})
		c.Assert(err, IsNil, cmt)
		c.Assert(resolved, HasLen, 1, cmt)
		c.Assert(confdb.JoinAccessors(resolved[0]), Equals, t.expected, cmt)
	}
}

func (*viewSuite) TestViewUnsetConstraintsResolvedBeforeRemoval(c *C) {
	// Removal targets must all be resolved against the databag before any removal
	// is applied. Otherwise, removing a field used by a filter of a later match
	// would prevent that match from being removed.
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "results.kind.{id}",
					"storage": "items.{id}[.kind={kind}].kind",
				},
				map[string]any{
					"request": "results.value.{id}",
					"storage": "items.{id}[.kind={kind}].value",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), map[string]any{
		"first": map[string]any{"kind": "remove", "value": "one", "extra": true},
	})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	err = view.Unset(bag, "results", map[string]any{"kind": "remove"})
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"first": map[string]any{"extra": true},
	})
}

func (*viewSuite) TestViewUnsetConstraintsResolvedBeforeRemovalList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "results.kind[{n}]",
					"storage": "items[{n}][.kind={kind}].kind",
				},
				map[string]any{
					"request": "results.value[{n}]",
					"storage": "items[{n}][.kind={kind}].value",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), []any{
		map[string]any{"kind": "remove", "value": "one", "extra": true},
		map[string]any{"kind": "keep", "value": "two"},
	})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	err = view.Unset(bag, "results", map[string]any{"kind": "remove"})
	c.Assert(err, IsNil)

	value, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, []any{
		map[string]any{"extra": true},
		map[string]any{"kind": "keep", "value": "two"},
	})
}

func (*viewSuite) TestViewUnsetConstraintSelectsAncestorOnly(c *C) {
	// A whole matching entry and one of its nested fields can both be selected by
	// the same request. The ancestor removal subsumes the descendant one.
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "items.{id}",
					"storage": "items.{id}[.kind={kind}]",
					"access":  "write",
				},
				map[string]any{
					"request": "items.{id}.value",
					"storage": "items.{id}[.kind={kind}].value",
					"access":  "write",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), map[string]any{
		"first":  map[string]any{"kind": "remove", "value": "one", "extra": true},
		"second": map[string]any{"kind": "keep", "value": "two"},
	})
	c.Assert(err, IsNil)

	databag := newWitnessDatabag(bag)
	view := schema.View("foo")
	err = view.Unset(databag, "items", map[string]any{"kind": "remove"})
	c.Assert(err, IsNil)
	c.Assert(databag.getUnsetPaths(), DeepEquals, []string{"items.first"})

	value, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"second": map[string]any{"kind": "keep", "value": "two"},
	})
}

func (*viewSuite) TestViewUnsetConstraintDeduplicatesTargets(c *C) {
	// Two rules can resolve to the same concrete target. Without deduplicating,
	// a list element would be removed twice and, after the first removal shifted
	// the indexes, the second removal would drop an unrelated element.
	views := map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "results.all[{n}]",
					"storage": "items[{n}][.kind={kind}]",
				},
				map[string]any{
					"request": "results.selected[{item}]",
					"storage": "items[{item}][.kind={kind}]",
				},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "confdb", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), []any{
		map[string]any{"kind": "remove"},
		map[string]any{"kind": "remove"},
		map[string]any{"kind": "keep"},
	})
	c.Assert(err, IsNil)

	databag := newWitnessDatabag(bag)
	view := schema.View("foo")
	err = view.Unset(databag, "results", map[string]any{"kind": "remove"})
	c.Assert(err, IsNil)
	c.Assert(databag.getUnsetPaths(), DeepEquals, []string{"items[1]", "items[0]"})

	value, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, []any{
		map[string]any{"kind": "keep"},
	})
}

func (*viewSuite) TestParsePathsWithFieldFilters(c *C) {
	type testcase struct {
		path    string
		filters []map[string]string
		err     string
	}

	tcs := []testcase{
		{
			path:    "snaps.{snap}[.status={status}][.version={version}]",
			filters: []map[string]string{nil, {"status": "status", "version": "version"}},
		},
		{
			path:    "foo[{n}][.bar={baz}]",
			filters: []map[string]string{nil, {"bar": "baz"}},
		},
		{
			path: "foo[{n}][.]",
			err:  "field filter must be in the format [.<field>={<param_name>}]",
		},
		{
			path: "foo[{n}][.foo]",
			err:  "field filter must be in the format [.<field>={<param_name>}]",
		},
		{
			path: "foo[{n}][.foo={}]",
			err:  "field filter must be in the format [.<field>={<param_name>}]",
		},
		{
			path: "foo[{n}][.={}]",
			err:  "field filter must be in the format [.<field>={<param_name>}]",
		},
		{
			path: "foo[{n}][.bar={abc}][.bar={cba}]",
			err:  "cannot apply more than one filter to the same field: [.bar={abc}] and [.bar={cba}]",
		},
		{
			path:    "foo[{n}][.bar={abc}].some[.bar={cba}]",
			filters: []map[string]string{nil, {"bar": "abc"}, {"bar": "cba"}},
		},
		{
			path:    "foo[.bar={abc}][{n}]",
			filters: []map[string]string{{"bar": "abc"}, nil},
		},
		{
			path: "foo[",
			err:  `invalid subkey "["`,
		},
		{
			// invalid UTF-8
			path: "foo\xc5",
			err:  "non UTF-8 character",
		},
		{
			path: "foo[\xc5",
			err:  "non UTF-8 character",
		},
		{
			path: "foo[.\xc5",
			err:  "non UTF-8 character",
		},
		{
			// actual replacement character in the string is valid UTF-8
			path: "foo�",
			err:  `subkey "foo�" must conform to base format "[a-z](?:-?[a-z0-9])*"`,
		},
		{
			path: "foo[{n}][.bar={baz}",
			err:  "field filter terminated unexpectedly: must be in the format [.<field>={<param_name>}]",
		},
		{
			path: "foo[{n}][._foo={abc}].some",
			err:  "invalid field filter [._foo={abc}]: both field and placeholder name must conform to ^[a-z](?:-?[a-z0-9])*$",
		},
		{
			path: "foo[{n}][.foo={0foo}].some",
			err:  "invalid field filter [.foo={0foo}]: both field and placeholder name must conform to ^[a-z](?:-?[a-z0-9])*$",
		},
		{
			path: "foo[.bar={bar}]baz",
			err:  "invalid sub-key: field filters, if present, must be at the end of a sub-key",
		},
		{
			path: "foo[.bar={bar}]0",
			err:  "invalid sub-key: field filters, if present, must be at the end of a sub-key",
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("testcase %d/%d", i+1, len(tcs))

		opts := confdb.ParseOptions{AllowPlaceholders: true}
		accs, err := confdb.ParsePathIntoAccessors(tc.path, opts)
		if tc.err != "" {
			c.Assert(err, NotNil, cmt)
			c.Assert(err.Error(), Equals, tc.err, cmt)
			continue
		}
		c.Assert(err, IsNil, cmt)
		c.Assert(accs, HasLen, len(tc.filters), cmt)

		for e, acc := range accs {
			c.Assert(acc.FieldFilters(), DeepEquals, tc.filters[e], cmt)
		}
	}
}

func (*viewSuite) TestParsePathNormalizesListIndexes(c *C) {
	accessors, err := confdb.ParsePathIntoAccessors("foo[000][01]", confdb.ParseOptions{})
	c.Assert(err, IsNil)
	c.Check(confdb.JoinAccessors(accessors), Equals, "foo[0][1]")
}

func (*viewSuite) TestFieldFilterPathMismatch(c *C) {
	_, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"bar": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "foo[{m}]", "storage": "foo[.bar={bar}][{m}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, NotNil)
	c.Assert(err.Error(), Equals, `cannot define view "foo": can only apply field filters to maps but "foo[.bar={bar}][{m}]" expects list after filters`)

	schema, err := confdb.ParseStorageSchema([]byte(`{
	"schema": {
		"foo": {
			"type": "array",
			"values": "bool"
		}
	}
}`))
	c.Assert(err, IsNil)

	_, err = confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{"request": "foo[{m}]", "storage": "foo[{m}][.bar={bar}]"},
			},
		},
	}, schema)
	c.Assert(err, NotNil)
	c.Assert(err.Error(), Equals, `cannot define view "foo": field filters can only be applied to maps but schema at foo[{m}][.bar={bar}] expects bool`)
}

func (*viewSuite) TestContentStoragePathsRequireMatchingFieldFilters(c *C) {
	views := func(parentStorage, childStorage string) map[string]any {
		return map[string]any{
			"foo": map[string]any{
				"parameters": map[string]any{"kind": map[string]any{}},
				"rules": []any{
					map[string]any{
						"request": "foo", "storage": parentStorage,
						"content": []any{map[string]any{"storage": childStorage}},
					},
				},
			},
		}
	}

	_, err := confdb.NewSchema("acc", "confdb", views("foo", "bar[.kind={kind}]"), confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, `cannot define view "foo": storage paths "foo" and "foo.bar\[.kind=\{kind\}\]" access overlapping data with different field filters`)

	_, err = confdb.NewSchema("acc", "confdb", views("foo[.kind={kind}]", "bar"), confdb.NewJSONSchema())
	c.Assert(err, IsNil)
}

func (*viewSuite) TestMismatchedFiltersRejectedWhenRequestAndStoragePathsOverlap(c *C) {
	_, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "results.{group}.{item}",
					"storage": "shared.{group}.{item}[.kind={kind}]",
				},
				map[string]any{
					"request": "results.all.{item}",
					"storage": "shared.all.{item}",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, `cannot define view "foo": storage paths "shared.\{group\}.\{item\}\[.kind=\{kind\}\]" and "shared.all.\{item\}" access overlapping data with different field filters`)
}

func (*viewSuite) TestMismatchedFiltersAllowedWhenRequestPathsDiverge(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "results.filtered.{item}",
					"storage": "shared.{item}[.kind={kind}]",
					"access":  "read",
				},
				map[string]any{
					"request": "results.all.{item}",
					"storage": "shared.{item}",
					"access":  "read",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "shared"), map[string]any{
		"a": map[string]any{"kind": "wanted", "value": "A"},
		"b": map[string]any{"kind": "other", "value": "B"},
	})
	c.Assert(err, IsNil)

	value, err := schema.View("foo").Get(bag, "results", map[string]any{"kind": "wanted"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(value, DeepEquals, map[string]any{
		"filtered": map[string]any{
			"a": map[string]any{"kind": "wanted", "value": "A"},
		},
		"all": map[string]any{
			"a": map[string]any{"kind": "wanted", "value": "A"},
			"b": map[string]any{"kind": "other", "value": "B"},
		},
	})
}

func (*viewSuite) TestFieldFilterConstraints(c *C) {
	type testcase struct {
		name  string
		rules []any
		err   string
	}

	tcs := []testcase{
		{
			name: "list access below filtered field",
			rules: []any{
				map[string]any{"storage": "items.{key}[.kind={kind}].kind[{n}]"},
			},
			err: `storage path "items.{key}[.kind={kind}].kind[{n}]" cannot access below filtered field "kind": constraint values must be scalars`,
		},
		{
			name: "map access below field filtered on literal key",
			rules: []any{
				map[string]any{"storage": "items[.kind={kind}].kind.detail"},
			},
			err: `storage path "items[.kind={kind}].kind.detail" cannot access below filtered field "kind": constraint values must be scalars`,
		},
		{
			name: "direct access to filtered field",
			rules: []any{
				map[string]any{"storage": "items.{key}[.kind={kind}].kind"},
			},
		},
		{
			name: "filtered child storage path overlaps unfiltered parent",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}].name"},
				map[string]any{"request": "filtered", "storage": "foo"},
			},
			err: `storage paths "foo.{key}[.kind={kind}].name" and "foo" access overlapping data with different field filters`,
		},
		{
			name: "same storage path uses different filter parameters",
			rules: []any{
				map[string]any{"request": "filtered.left.{key}", "storage": "foo.{key}[.kind={kind}]"},
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={other}]"},
			},
			err: `storage paths "foo.{key}[.kind={kind}]" and "foo.{key}[.kind={other}]" access overlapping data with different field filters`,
		},
		{
			name: "same storage data is filtered at different levels",
			rules: []any{
				map[string]any{"request": "filtered.value", "storage": "foo[.kind={kind}].bar"},
				map[string]any{"request": "filtered", "storage": "foo.bar[.kind={kind}]"},
			},
			err: `storage paths "foo[.kind={kind}].bar" and "foo.bar[.kind={kind}]" access overlapping data with different field filters`,
		},
		{
			name: "storage paths diverge after different filters",
			rules: []any{
				map[string]any{"request": "filtered", "storage": "foo[.kind={kind}].bar"},
				map[string]any{"request": "filtered.other", "storage": "foo[.kind={other}].baz"},
			},
		},
		{
			name: "filter consistency excludes first write-only rule",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar", "access": "read"},
			},
		},
		{
			name: "filter consistency excludes second write-only rule",
			rules: []any{
				map[string]any{"request": "filtered.bar", "storage": "foo.bar", "access": "read"},
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}]", "access": "write"},
			},
		},
		{
			name: "write-only rules must use consistent filters",
			rules: []any{
				map[string]any{"request": "items.{item}", "storage": "items.{item}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "items.target", "storage": "items.target", "access": "write"},
			},
			err: `storage paths "items.{item}[.kind={kind}]" and "items.target" access overlapping data with different field filters`,
		},
		{
			name: "divergent write request paths share a matching prefix",
			rules: []any{
				map[string]any{"request": "results.filtered.{item}", "storage": "shared.{item}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "results.all.{item}", "storage": "shared.{item}", "access": "write"},
			},
			err: `storage paths "shared.{item}[.kind={kind}]" and "shared.{item}" access overlapping data with different field filters`,
		},
		{
			name: "divergent write request paths do not share a matching prefix",
			rules: []any{
				map[string]any{"request": "filtered.{item}", "storage": "shared.{item}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "all.{item}", "storage": "shared.{item}", "access": "write"},
			},
		},
		{
			name: "placeholder and literal write request paths share a matching prefix",
			rules: []any{
				map[string]any{"request": "{scope}.filtered.{item}", "storage": "shared.{scope}.{item}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "results.all.{item}", "storage": "shared.results.{item}", "access": "write"},
			},
			err: `storage paths "shared.{scope}.{item}[.kind={kind}]" and "shared.results.{item}" access overlapping data with different field filters`,
		},
		{
			name: "write and read-write rules must use consistent filters",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}]", "access": "write"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar", "access": "read-write"},
			},
			err: `storage paths "foo.{key}[.kind={kind}]" and "foo.bar" access overlapping data with different field filters`,
		},
		{
			name: "read and read-write rules must use consistent filters",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}]", "access": "read"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar", "access": "read-write"},
			},
			err: `storage paths "foo.{key}[.kind={kind}]" and "foo.bar" access overlapping data with different field filters`,
		},
		{
			name: "placeholder and literal storage paths use matching filters",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}]"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar[.kind={kind}]"},
			},
		},
		{
			name: "repeated placeholder overlaps different literal values",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}.{key}[.kind={kind}]"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar.baz"},
			},
			err: `storage paths "foo.{key}.{key}[.kind={kind}]" and "foo.bar.baz" access overlapping data with different field filters`,
		},
		{
			name: "differently named repeated placeholders overlap",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}.{key}[.kind={kind}]"},
				map[string]any{"request": "filtered.{other}", "storage": "foo.{other}.{other}"},
			},
			err: `storage paths "foo.{key}.{key}[.kind={kind}]" and "foo.{other}.{other}" access overlapping data with different field filters`,
		},
		{
			name: "storage index placeholders overlap with different filters",
			rules: []any{
				map[string]any{"request": "filtered[{n}]", "storage": "foo[{n}][.kind={kind}]"},
				map[string]any{"request": "filtered[{n}].bar", "storage": "foo[{n}].bar"},
			},
			err: `storage paths "foo[{n}][.kind={kind}]" and "foo[{n}].bar" access overlapping data with different field filters`,
		},
		{
			name: "map and list storage paths do not overlap",
			rules: []any{
				map[string]any{"request": "result.{key}", "storage": "foo.{key}[.kind={kind}]"},
				map[string]any{"request": "result.items[{n}]", "storage": "foo[{n}]"},
			},
		},
		{
			name: "equivalent filters can be declared in different order",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}][.type={other}]"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar[.type={other}][.kind={kind}]"},
			},
		},
		{
			name: "same filter fields use swapped parameters",
			rules: []any{
				map[string]any{"request": "filtered.{key}", "storage": "foo.{key}[.kind={kind}][.type={other}]"},
				map[string]any{"request": "filtered.bar", "storage": "foo.bar[.kind={other}][.type={kind}]"},
			},
			err: `storage paths "foo.{key}[.kind={kind}][.type={other}]" and "foo.bar[.kind={other}][.type={kind}]" access overlapping data with different field filters`,
		},
	}

	for i, tc := range tcs {
		views := map[string]any{
			"foo": map[string]any{
				"parameters": map[string]any{
					"kind":  map[string]any{},
					"other": map[string]any{},
				},
				"rules": tc.rules,
			},
		}
		_, err := confdb.NewSchema("acc", "confdb", views, confdb.NewJSONSchema())
		cmt := Commentf("testcase %d/%d: %s", i+1, len(tcs), tc.name)
		if tc.err == "" {
			c.Assert(err, IsNil, cmt)
		} else {
			c.Assert(err, ErrorMatches, regexp.QuoteMeta(`cannot define view "foo": `+tc.err), cmt)
		}
	}
}

func (*viewSuite) TestFieldFilteringBasic(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"status":  map[string]any{},
				"version": map[string]any{},
			},

			"rules": []any{
				map[string]any{"request": "snaps.{snap}", "storage": "snaps.{snap}[.status={status}][.version={version}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()

	err = bag.Set(parsePath(c, "snaps"), map[string]any{
		"snap-a": map[string]any{
			"status":  "disabled",
			"version": "1.0",
		},
		"snap-b": map[string]any{
			"status":  "disabled",
			"version": "2",
		},
		"snap-c": map[string]any{
			"status":  "enabled",
			"version": "2",
		},
	})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	val, err := view.Get(bag, "", map[string]any{"status": "disabled"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"snaps": map[string]any{
			"snap-a": map[string]any{
				"status":  "disabled",
				"version": "1.0",
			},
			"snap-b": map[string]any{
				"status":  "disabled",
				"version": "2",
			},
		},
	})

	// several constraints are ANDed
	val, err = view.Get(bag, "snaps", map[string]any{"status": "disabled", "version": "2"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"snap-b": map[string]any{
			"status":  "disabled",
			"version": "2",
		},
	})
}

func (*viewSuite) TestFieldFilteringManyLevels(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"users": map[string]any{
			"parameters": map[string]any{
				"age": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "users.{user}.{pet}", "storage": "{user}[.age={age}].{pet}"},
			},
		},
		"pet-kinds": map[string]any{
			"parameters": map[string]any{
				"toy": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "pet-kinds.{user}.{pet}", "storage": "{user}.{pet}[.toy={toy}].kind"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "alice"), map[string]any{
		"age": "21",
		"garfield": map[string]any{
			"toy":  "ball",
			"kind": "cat",
		},
	})
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "bob"), map[string]any{
		"age": "30",
		"odie": map[string]any{
			"toy":  "ball",
			"kind": "dog",
		},
	})
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "charlie"), map[string]any{
		"age": "21",
		"scruffles": map[string]any{
			"toy":  "bone",
			"kind": "dog",
		},
	})
	c.Assert(err, IsNil)

	view := schema.View("users")
	val, err := view.Get(bag, "users", map[string]any{"age": "21"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals,
		map[string]any{
			"alice": map[string]any{
				"age": "21",
				"garfield": map[string]any{
					"toy":  "ball",
					"kind": "cat",
				},
			},
			"charlie": map[string]any{
				"age": "21",
				"scruffles": map[string]any{
					"toy":  "bone",
					"kind": "dog",
				},
			},
		})

	view = schema.View("pet-kinds")
	val, err = view.Get(bag, "pet-kinds", map[string]any{"toy": "ball"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals,
		map[string]any{
			"alice": map[string]any{
				"garfield": "cat",
			},
			"bob": map[string]any{
				"odie": "dog",
			},
		})
}

func (*viewSuite) TestFilteringNoData(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"top": map[string]any{
			"parameters": map[string]any{
				"field": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "{foo}", "storage": "{foo}[.baz={field}]"},
			},
		},
		"nested": map[string]any{
			"parameters": map[string]any{
				"field": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "a.b.c", "storage": "a.b.c[.d={field}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()

	view := schema.View("top")
	_, err = view.Get(bag, "", map[string]any{"field": "baz"}, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	err = view.Set(bag, "foo", map[string]any{
		"bar": "a",
		"baz": "b",
	}, nil)
	c.Assert(err, IsNil)

	// pruning top level map
	val, err := view.Get(bag, "foo", map[string]any{"field": "not-there"}, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	err = view.Set(bag, "a", map[string]any{"b": map[string]any{"c": map[string]any{"d": "value"}}}, nil)
	c.Assert(err, IsNil)

	// pruning several nested levels down
	view = schema.View("nested")
	val, err = view.Get(bag, "a", map[string]any{"field": "not-there"}, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (*viewSuite) TestFieldFilteringNestedUnderList(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"field": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "foo[{n}]", "storage": "foo[{n}][.baz={field}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = view.Set(bag, "foo", []any{
		map[string]any{"baz": "a"},
		map[string]any{"baz": "b"},
	}, nil)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "foo", map[string]any{"field": "a"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{map[string]any{"baz": "a"}})
}

func (*viewSuite) TestListFiltering(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"path": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "vm[{n}]", "storage": "sys.vm[{n}][.path={path}]"},
				map[string]any{"request": "vm-value[{n}]", "storage": "sys.vm[{n}][.path={path}].value"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()

	err = bag.Set(parsePath(c, "sys.vm"),
		[]any{
			map[string]any{
				"path":  "dirty_bytes",
				"value": "10",
			},
			map[string]any{
				"path":  "dirty_ratio",
				"value": "20",
			},
			map[string]any{
				"path":  "dirty_background_bytes",
				"value": "0",
			},
		})
	c.Assert(err, IsNil)

	view := schema.View("foo")
	val, err := view.Get(bag, "vm", map[string]any{"path": "dirty_bytes"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals,
		[]any{
			map[string]any{
				"path":  "dirty_bytes",
				"value": "10",
			},
		})

	val, err = view.Get(bag, "vm-value", map[string]any{"path": "dirty_bytes"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, []any{"10"})

	val, err = view.Get(bag, "vm[0]", map[string]any{"path": "not-there"}, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	val, err = view.Get(bag, "vm", map[string]any{"path": "not-there"}, confdb.AdminAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (*viewSuite) TestSetListIndexesInNumericOrder(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"rules": []any{
				map[string]any{
					"request": "settings[{n}]",
					"storage": "items[{n}]",
				},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	// has 11 elements so we test that settings[10] sorts after settings[9]
	// (i.e., they're not lexicographically sorted)
	value := []any{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K"}
	err = view.Set(bag, "settings", value, nil)
	c.Assert(err, IsNil)
}

func (*viewSuite) TestFieldFilteringNotString(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"bar": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "foo.bar", "storage": "foo[.bar={bar}].bar"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = view.Set(bag, "foo.bar", true, nil)
	c.Assert(err, IsNil)

	// can't unmarshal the boolean as string so considered as not matching
	val, err := view.Get(bag, "foo", map[string]any{"bar": "true"}, confdb.AdminAccess)
	c.Check(err, testutil.ErrorIs, &confdb.NoDataError{})
	c.Assert(val, IsNil)
}

func (*viewSuite) TestTypedFilteringConstraints(c *C) {
	schema, err := confdb.NewSchema("acc", "confdb", map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"num":  map[string]any{},
				"str":  map[string]any{},
				"bool": map[string]any{},
			},
			"rules": []any{
				map[string]any{"request": "bar.{baz}", "storage": "bar.{baz}[.num={num}][.str={str}][.bool={bool}]"},
			},
		},
	}, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	err = bag.Set(parsePath(c, "bar"), map[string]any{
		"a": map[string]any{
			"num":  99,
			"str":  "foo",
			"bool": false,
		},
		"b": map[string]any{
			"num":  1,
			"str":  "bar",
			"bool": false,
		},
		"c": map[string]any{
			"num":  1,
			"str":  "foo",
			"bool": true,
		},
	})
	c.Assert(err, IsNil)

	type testcase struct {
		constraint map[string]any
		result     any
	}

	tcs := []testcase{
		{
			constraint: map[string]any{"num": float64(99)},
			result: map[string]any{
				"a": map[string]any{
					"num":  float64(99),
					"str":  "foo",
					"bool": false,
				},
			},
		},
		{
			constraint: map[string]any{"str": "bar"},
			result: map[string]any{
				"b": map[string]any{
					"num":  float64(1),
					"str":  "bar",
					"bool": false,
				},
			},
		},
		{
			constraint: map[string]any{"bool": true},
			result: map[string]any{
				"c": map[string]any{
					"num":  float64(1),
					"str":  "foo",
					"bool": true,
				},
			},
		},
		// check we don't confuse these with the non-string versions of the same value
		{
			constraint: map[string]any{"bool": "true"},
		},
		{
			constraint: map[string]any{"num": "1"},
		},
		{
			constraint: map[string]any{"num": "1.0"},
		},
	}

	for i, tc := range tcs {
		cmt := Commentf("testcase %d/%d", i+1, len(tcs))
		val, err := view.Get(bag, "bar", tc.constraint, confdb.AdminAccess)

		if tc.result == nil {
			c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
		} else {
			c.Assert(err, IsNil, cmt)
			c.Assert(val, DeepEquals, tc.result, cmt)
		}
	}
}

func (s *viewSuite) TestConfdbSchemaParameters(c *C) {
	type testcase struct {
		parameters any
		err        string
	}

	tcs := []testcase{
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "optional",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "required",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "required-on-read",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "required-on-write",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"summary": "very descriptive",
				},
			},
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": "invalid",
				},
			},
			err: `.*: expected "presence" to be one of "optional", "required-on-write", "required-on-read", "required" or empty but was "invalid"`,
		},
		{
			parameters: []map[string]any{{
				"status": map[string]any{
					"presence": "invalid",
				},
			},
			},
			err: `.*expected optional "parameters" to be map but got \[\]map\[string\]interface {}`,
		},
		{
			parameters: map[string]any{
				"status": map[string]any{
					"presence": 99,
				},
			},
			err: `.*invalid parameter "status": expected presence to be string but got int`,
		},
		{
			parameters: map[string]any{
				"status": []map[string]any{
					{"presence": "optional"},
				},
			},
			err: `.*invalid parameter "status": expected map of strings but got \[\]map\[string\]interface {}`,
		},
		// optional case is covered by any previous test that doesn't define parameters
	}

	for i, tc := range tcs {
		views := map[string]any{
			"wifi-setup": map[string]any{
				"parameters": tc.parameters,
				"rules": []any{
					map[string]any{
						"request": "snaps.{name}.plugs.{plug}",
						"storage": "snaps.{name}[.status={status}].plugs.{plug}",
					},
				},
			},
		}

		cmt := Commentf("test %d/%d", i+1, len(tcs))
		schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
		if tc.err != "" {
			c.Assert(err, ErrorMatches, tc.err, cmt)
			c.Assert(schema, IsNil, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
			c.Assert(schema, NotNil, cmt)
		}
	}
}

func (s *viewSuite) TestConfdbSchemaParametersCrossCheck(c *C) {
	views := map[string]any{
		"wifi-setup": map[string]any{
			"parameters": map[string]any{
				"a": map[string]any{"presence": "optional"},
			},
			"rules": []any{
				map[string]any{
					"request": "foo.baz",
					"storage": "foo[.a={a}].baz[.b={b}]",
				},
			},
		},
	}

	_, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, ErrorMatches, `.*filter parameter "b" must be declared in "parameters" stanza`)
}

func (s *viewSuite) TestConfdbGetFilterCheck(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			"parameters": map[string]any{
				"a": map[string]any{"presence": "required-on-read"},
				"b": map[string]any{"presence": "required"},
			},
			"rules": []any{
				map[string]any{
					"request": "foo.baz",
					"storage": "foo[.a={a}].bar[.b={b}]",
				},
				map[string]any{
					"request": "xyz.a",
					"storage": "xyz.a[.a={a}]",
				},
				map[string]any{
					"request": "xyz.b",
					"storage": "xyz.b[.b={b}]",
				},
			},
		},
	}

	schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")

	_, err = view.Get(bag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot get "foo.baz": filter parameters "a", "b" must be constrained`)

	_, err = view.Get(bag, "foo", map[string]any{"b": "b"}, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot get "foo.baz": filter parameter "a" must be constrained`)

	_, err = view.Get(bag, "foo", map[string]any{"a": "a"}, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, `cannot get "foo.baz": filter parameter "b" must be constrained`)

	_, err = view.Get(bag, "xyz", nil, confdb.AdminAccess)
	c.Assert(err, ErrorMatches, "cannot get \"xyz.a\": filter parameter \"a\" must be constrained\n"+
		`cannot get "xyz.b": filter parameter "b" must be constrained`)

	_, err = view.Get(bag, "foo", map[string]any{"a": "a", "b": "b"}, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestFilteringSubkey(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			// don't need "parameters" stanza to filter based on sub-keys
			"rules": []any{
				map[string]any{"request": "foo.{bar}.baz", "storage": "foo.{bar}.baz"},
			},
		},
	}

	schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = bag.Set(parsePath(c, "foo"), map[string]any{
		"a": map[string]any{"baz": "a"},
		"b": map[string]any{"baz": "b"},
	})
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"a": map[string]any{"baz": "a"},
		"b": map[string]any{"baz": "b"},
	})

	val, err = view.Get(bag, "foo", map[string]any{"bar": "b"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"b": map[string]any{"baz": "b"},
	})

	val, err = view.Get(bag, "foo", map[string]any{"bar": "a"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"a": map[string]any{"baz": "a"},
	})

	_, err = view.Get(bag, "foo", map[string]any{"bar": "c"}, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestFilterNestedSubkey(c *C) {
	views := map[string]any{
		"foo": map[string]any{
			// don't need "parameters" stanza to filter based on sub-keys
			"rules": []any{
				map[string]any{"request": "foo.{bar}.{baz}", "storage": "foo.{bar}.{baz}"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "foo", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = bag.Set(parsePath(c, "foo"), map[string]any{
		"a": map[string]any{
			"c": "1",
			"d": "1",
		},
		"b": map[string]any{
			"c": "1",
			"d": "1",
		},
	})
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "foo", map[string]any{"baz": "c"}, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{
		"a": map[string]any{
			"c": "1",
		},
		"b": map[string]any{
			"c": "1",
		},
	})

	_, err = view.Get(bag, "foo", map[string]any{"baz": "e"}, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})

	err = view.Unset(bag, "foo", nil)
	c.Assert(err, IsNil)

	err = bag.Set(parsePath(c, "foo"), map[string]any{
		"a": map[string]any{
			"c": "1",
		},
		"b": map[string]any{
			"d": "1",
		},
	})
	c.Assert(err, IsNil)

	_, err = view.Get(bag, "foo", map[string]any{"baz": "c", "bar": "b"}, confdb.AdminAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.NoDataError{})
}

func (s *viewSuite) TestGetSecretData(c *C) {
	views := map[string]any{
		"foo": map[string]any{"rules": []any{
			map[string]any{"request": "foo.bar", "storage": "foo.bar"},
		}},
	}
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"bar": {
					"type": "string",
					"visibility": "secret"
				}
			}
		}
	}
}`)
	storageSchema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)
	schema, err := confdb.NewSchema("acc", "foo", views, storageSchema)
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = bag.Set(parsePath(c, "foo.bar"), "secret")
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "foo.bar", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "secret")

	val, err = view.Get(bag, "foo.bar", nil, confdb.UnprivilegedAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.UnauthorizedAccessError{})
	c.Assert(err.Error(), Equals, `cannot get "foo.bar" through acc/foo/foo: unauthorized access`)

	val, err = view.Get(bag, "foo", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{"bar": "secret"})

	val, err = view.Get(bag, "foo", nil, confdb.UnprivilegedAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.UnauthorizedAccessError{})
	c.Assert(err.Error(), Equals, `cannot get "foo" through acc/foo/foo: unauthorized access`)
	c.Assert(val, IsNil)
}

func (s *viewSuite) TestGetSecretDataDiffStoragePath(c *C) {
	views := map[string]any{
		"foo": map[string]any{"rules": []any{
			map[string]any{"request": "baz.eph", "storage": "foo.bar"},
		}},
	}
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"bar": {
					"type": "string",
					"visibility": "secret"
				}
			}
		}
	}
}`)
	storageSchema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)
	schema, err := confdb.NewSchema("acc", "foo", views, storageSchema)
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = bag.Set(parsePath(c, "foo.bar"), "secret")
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "baz.eph", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "secret")

	val, err = view.Get(bag, "baz.eph", nil, confdb.UnprivilegedAccess)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.UnauthorizedAccessError{})
	c.Assert(err.Error(), Equals, `cannot get "baz.eph" through acc/foo/foo: unauthorized access`)

	val, err = view.Get(bag, "baz", nil, confdb.AdminAccess)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{"eph": "secret"})

	val, err = view.Get(bag, "baz", nil, confdb.UnprivilegedAccess)
	c.Assert(err, testutil.ErrorIs, &confdb.UnauthorizedAccessError{})
	c.Assert(err, ErrorMatches, `cannot get "baz" through acc/foo/foo: unauthorized access`)
	c.Assert(val, IsNil)
}

func (s *viewSuite) TestGetDataFromSecretPath(c *C) {
	views := map[string]any{
		"foo": map[string]any{"rules": []any{
			map[string]any{"request": "foo.{a}", "storage": "foo.{a}"},
			map[string]any{"request": "foo.bar.baz", "storage": "foo.bar.baz"},
		}},
	}
	schemaStr := []byte(`{
	"schema": {
		"foo": {
			"schema": {
				"bar": {
					"schema": {
						"baz": "string"
					},
					"visibility": "secret"
				},
				"eph": "string"
			}
		}
	}
}`)
	storageSchema, err := confdb.ParseStorageSchema(schemaStr)
	c.Assert(err, IsNil)
	schema, err := confdb.NewSchema("acc", "foo", views, storageSchema)
	c.Assert(err, IsNil)

	bag := confdb.NewJSONDatabag()
	view := schema.View("foo")
	err = bag.Set(parsePath(c, "foo"), map[string]any{
		"bar": map[string]any{"baz": "b"},
		"eph": "e"},
	)
	c.Assert(err, IsNil)

	val, err := view.Get(bag, "foo.bar.baz", nil, 0)
	c.Assert(err, IsNil)
	c.Assert(val, Equals, "b")

	val, err = view.Get(bag, "foo.bar.baz", nil, 1000)
	c.Assert(val, IsNil)
	c.Assert(err, testutil.ErrorIs, &confdb.UnauthorizedAccessError{})
	c.Assert(err.Error(), Equals, `cannot get "foo.bar.baz" through acc/foo/foo: unauthorized access`)

	val, err = view.Get(bag, "foo", nil, 0)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{"bar": map[string]any{"baz": "b"}, "eph": "e"})

	val, err = view.Get(bag, "foo", nil, 1000)
	c.Assert(err, IsNil)
	c.Assert(val, DeepEquals, map[string]any{"eph": "e"})
}

// matches field filters
var fieldFilterReg = regexp.MustCompile(fmt.Sprintf("\\[\\.%[1]s={%[1]s}\\]", confdb.SubkeyRegex))

// matches anything that begins with a '[' and does not have a '[' or a '.'
var indexReg = `\[[^.\[]*`

// matches everything except for a '[' or a '.'
var variables = `[^.\[]+`

var subkeyOnlyReg = regexp.MustCompile(fmt.Sprintf("%s|%s|%s", fieldFilterReg, indexReg, variables))
var subkeyWithDot = regexp.MustCompile(fmt.Sprintf("%s|[.]", subkeyOnlyReg))

func (*viewSuite) TestSubkeyRegex(c *C) {
	s := "[∀.∃][.0][..[.a={e}]]"
	d := subkeyWithDot.FindAllString(s, -1)
	c.Check(len(d), Equals, 11)
	c.Check(d[0], Equals, "[∀")
	c.Check(d[1], Equals, ".")
	c.Check(d[2], Equals, "∃]")
	c.Check(d[3], Equals, "[")
	c.Check(d[4], Equals, ".")
	c.Check(d[5], Equals, "0]")
	c.Check(d[6], Equals, "[")
	c.Check(d[7], Equals, ".")
	c.Check(d[8], Equals, ".")
	c.Check(d[9], Equals, "[.a={e}]")
	c.Check(d[10], Equals, "]")
	d = subkeyOnlyReg.FindAllString(s, -1)
	c.Check(len(d), Equals, 7)
	c.Check(d[0], Equals, "[∀")
	c.Check(d[1], Equals, "∃]")
	c.Check(d[2], Equals, "[")
	c.Check(d[3], Equals, "0]")
	c.Check(d[4], Equals, "[")
	c.Check(d[5], Equals, "[.a={e}]")
	c.Check(d[6], Equals, "]")
}

func hasInvalidSubkeys(s string, o confdb.ParseOptions) bool {
	subStrings := subkeyOnlyReg.FindAllString(s, -1)
	for _, ss := range subStrings {
		// valid if it's a basic sub-key
		if confdb.ValidSubkey.MatchString(ss) ||
			// or it's a placeholder and we're expecting them
			(confdb.ValidPlaceholder.MatchString(ss) && o.AllowPlaceholders) ||
			// or it's an index and we're expecting them
			(confdb.ValidIndexSubkey.MatchString(ss) && !o.ForbidIndexes) ||
			// or it's an index placeholder and we're expecting them
			(confdb.ValidIndexPlaceholder.MatchString(ss) && o.AllowPlaceholders) {
			continue
		}
		return true
	}
	return false
}

func hasEmptySubkey(s string) bool {
	subStrings := subkeyWithDot.FindAllString(s, -1)
	if len(subStrings) == 0 {
		return true
	}
	if subStrings[0] == "." || subStrings[len(subStrings)-1] == "." {
		return true
	}
	// Only if partial paths are allowed can a path begin with '['
	if strings.HasPrefix(subStrings[0], "[") {
		return true
	}
	for i, ss := range subStrings {
		// A subkey can never begin with a '[' unless it's the first rune
		// Two successive '.' means an empty string subkey
		if i > 0 && subStrings[i-1] == "." && (strings.HasPrefix(ss, "[") || ss == ".") {
			return true
		}
	}
	return false
}

func hasUnexpectedFieldFilterTermination(s string) bool {
	subStrings := subkeyWithDot.FindAllString(s, -1)
	for i, ss := range subStrings {
		// The regex will break up any sequence that has "[." not followed by a closing ']'
		// The '[' with therefore always be alone as well as the '.'
		if i > 0 && subStrings[i-1] == "[" && ss == "." {
			return true
		}
	}
	return false
}

func isProblematicSubkeyError(s string) bool {
	return strings.Contains(s, "invalid subkey") ||
		strings.Contains(s, "must conform to base format") ||
		strings.Contains(s, "field filters, if present, must be at the end of a sub-key")
}

func isFieldFilterError(s string) bool {
	return strings.Contains(s, "field filter terminated unexpectedly") ||
		strings.Contains(s, "field filter must be in the format") ||
		strings.Contains(s, "invalid field filter")
}

func fuzzHelper(f *testing.F, o confdb.ParseOptions, seed string) {
	f.Add(seed)
	f.Fuzz(func(t *testing.T, s string) {
		accessors, err := confdb.ParsePathIntoAccessors(s, o)
		if err != nil && isProblematicSubkeyError(err.Error()) && hasInvalidSubkeys(s, o) {
			t.Skip()
		}
		if err != nil && err.Error() == "cannot have empty subkeys" && hasEmptySubkey(s) {
			t.Skip()
		}
		if err != nil && err.Error() == "non UTF-8 character" && !utf8.ValidString(s) {
			t.Skip()
		}
		if err != nil && isFieldFilterError(err.Error()) && hasUnexpectedFieldFilterTermination(s) {
			t.Skip()
		}
		if err != nil && strings.Contains(err.Error(), "cannot apply more than one filter to the same field") {
			t.Skip()
		}
		if err != nil {
			t.Errorf("encountered error %s with input %s", err, s)
		}
		expected := subkeyOnlyReg.FindAllString(s, -1)
		if len(accessors) == len(expected) {
			for i, e := range expected {
				if accessors[i].Type() == confdb.ListIndexType {
					index := strings.TrimLeft(e[1:len(e)-1], "0")
					if index == "" {
						index = "0"
					}
					e = "[" + index + "]"
				}
				if accessors[i].Access() != e {
					t.Errorf("unexpected type of accessor %T with name %s for element %s", accessors[i].Type(), accessors[i].Name(), e)
				}
			}
		} else if len(accessors) != len(expected)-len(fieldFilterReg.FindAllString(s, -1)) {
			t.Errorf("unexpected number of accessors %d vs. %d", len(accessors), len(expected))
		}
	})
}

func FuzzParsePathIntoAccessors(f *testing.F) {
	o := confdb.ParseOptions{AllowPlaceholders: false, ForbidIndexes: false}
	fuzzHelper(f, o, "foo-bar.baz[3][2]")
}

func FuzzParsePathIntoAccessorsAllowPlaceholders(f *testing.F) {
	o := confdb.ParseOptions{AllowPlaceholders: true, ForbidIndexes: false}
	fuzzHelper(f, o, "foo-bar[.status={status}].{baz}[{n}].foo[3][{m}]")
}

func FuzzParsePathIntoAccessorsAllowPlaceholdersForbidIndexes(f *testing.F) {
	o := confdb.ParseOptions{AllowPlaceholders: true, ForbidIndexes: true}
	fuzzHelper(f, o, "foo[.status={status}].{bar}.baz.foo[{n}][{m}]")
}

func (s *viewSuite) TestConstrainedWriteMap(c *C) {
	makeView := func(rules []any) *confdb.View {
		views := map[string]any{
			"test": map[string]any{
				"parameters": map[string]any{"kind": map[string]any{}},
				"rules":      rules,
			},
		}
		schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
		c.Assert(err, IsNil)
		return schema.View("test")
	}
	// Both views select items.<key>; the field view replaces individual fields.
	fieldView := makeView([]any{
		map[string]any{"request": "names.{key}", "storage": "items.{key}[.kind={kind}].name"},
		map[string]any{"request": "kinds.{key}", "storage": "items.{key}[.kind={kind}].kind"},
		map[string]any{"request": "nested-fields.{key}.{field}", "storage": "items.{key}[.kind={kind}].{field}.detail"},
	})
	wholeView := makeView([]any{
		map[string]any{"request": "names.{key}", "storage": "items.{key}[.kind={kind}]"},
	})

	initial := map[string]any{
		"a": map[string]any{"kind": "managed", "name": "old-a", "other": "preserve"},
		"b": map[string]any{"kind": "managed", "name": "old-b"},
		"c": map[string]any{"kind": "manual", "name": "keep"},
	}
	managed := map[string]any{"kind": "managed"}
	manual := map[string]any{"kind": "manual"}

	for _, tc := range []struct {
		name        string
		view        *confdb.View
		request     string
		value       any
		constraints map[string]any
		expected    map[string]any
		expectedErr string
	}{
		{
			name:        "field basic",
			view:        fieldView,
			request:     "names.a",
			value:       "new",
			constraints: managed,
			expected:    map[string]any{"a": "new", "b": "old-b", "c": "keep"},
		},
		{
			name:        "whole basic",
			view:        wholeView,
			request:     "names.a",
			value:       map[string]any{"name": "new"},
			constraints: managed,
			expected: map[string]any{
				"a": map[string]any{"kind": "managed", "name": "new"},
				"b": map[string]any{"kind": "managed", "name": "old-b"},
				"c": map[string]any{"kind": "manual", "name": "keep"},
			},
		},
		{
			// in map form the key placeholder is filled from the value, so the
			// selection path must restore the filters onto the concrete key. The
			// value omits "kind", so the entry keeps it only if the injection
			// writes it. Multiple keys also check the per-key grouping.
			name:        "whole basic with map value",
			view:        wholeView,
			request:     "names",
			value:       map[string]any{"a": map[string]any{"name": "new-a"}, "b": map[string]any{"name": "new-b"}},
			constraints: managed,
			expected: map[string]any{
				"a": map[string]any{"kind": "managed", "name": "new-a"},
				"b": map[string]any{"kind": "managed", "name": "new-b"},
				"c": map[string]any{"kind": "manual", "name": "keep"},
			},
		},
		{
			name:        "no matching entry",
			view:        fieldView,
			request:     "names.a",
			value:       "NOMATCH",
			constraints: manual,
			expectedErr: `cannot write "names.a": no matching entry to replace`,
		},
		{
			name:        "direct filter field conflicts with constraint",
			view:        fieldView,
			request:     "kinds.a",
			value:       "manual",
			constraints: managed,
			expectedErr: `cannot write field "kind": existing value conflicts with constraint "kind"`,
		},
		{
			name:        "direct filter field matches constraint",
			view:        fieldView,
			request:     "kinds.a",
			value:       "managed",
			constraints: managed,
			expected:    map[string]any{"a": "old-a", "b": "old-b", "c": "keep"},
		},
		{
			name:        "nested filter field placeholder conflicts even when leaf matches constraint",
			view:        fieldView,
			request:     "nested-fields.a.kind",
			value:       "managed",
			constraints: managed,
			expectedErr: `cannot write field "kind": existing value conflicts with constraint "kind"`,
		},
	} {
		cmt := Commentf("%s", tc.name)
		bag := newWitnessDatabag(confdb.NewJSONDatabag())
		c.Assert(bag.Set(parsePath(c, "items"), initial), IsNil, cmt)

		err := tc.view.Set(bag, tc.request, tc.value, tc.constraints)
		if tc.expectedErr != "" {
			c.Assert(err, ErrorMatches, tc.expectedErr, cmt)
			continue
		}
		c.Assert(err, IsNil, cmt)
		c.Check(bag.unsetPaths, HasLen, 0, cmt)

		got, err := tc.view.Get(bag, "names", nil, confdb.AdminAccess)
		c.Assert(err, IsNil, cmt)
		c.Check(got, DeepEquals, tc.expected, cmt)
	}
}

func (s *viewSuite) TestConstrainedWriteNoDataForMatchUnsetsScopedPath(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "names.name", "storage": "items[.kind={kind}].name"},
				map[string]any{"request": "names.other", "storage": "items[.kind={kind}].other"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")

	for _, tc := range []struct {
		name        string
		kind        string
		unsets      []string
		expected    string // expected stored name, empty when removed
		expectedErr string
	}{
		{
			name:   "matching entry is unset",
			kind:   "managed",
			unsets: []string{"items.name"},
		},
		{
			name:        "non-matching entry is rejected",
			kind:        "manual",
			expected:    "old-name",
			expectedErr: `cannot write "names": no matching entry to replace`,
		},
	} {
		cmt := Commentf("%s", tc.name)
		wb := newWitnessDatabag(confdb.NewJSONDatabag())
		err = wb.Set(parsePath(c, "items"), map[string]any{
			"kind":  tc.kind,
			"name":  "old-name",
			"other": "old-other",
		})
		c.Assert(err, IsNil, cmt)

		err = view.Set(wb, "names", map[string]any{"other": "new-other"}, map[string]any{"kind": "managed"})
		if tc.expectedErr != "" {
			c.Assert(err, ErrorMatches, tc.expectedErr, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}
		c.Check(wb.getUnsetPaths(), DeepEquals, tc.unsets, cmt)

		stored, err := wb.Get(parsePath(c, "items"), nil)
		c.Assert(err, IsNil, cmt)
		name := stored.(map[string]any)["name"]
		if tc.expected == "" {
			c.Check(name, IsNil, cmt)
		} else {
			c.Check(name, Equals, tc.expected, cmt)
		}
	}
}

func (s *viewSuite) TestConstrainedListWriteNoDataUnsetsElementField(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "names[{n}].name", "storage": "items[{n}][.kind={kind}].name"},
				map[string]any{"request": "names[{n}].label", "storage": "items[{n}][.kind={kind}].label"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")

	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), []any{
		map[string]any{"kind": "managed", "name": "old-a", "label": "old-a"},
		map[string]any{"kind": "managed", "name": "old-b", "label": "old-b"},
	})
	c.Assert(err, IsNil)

	// the second element has no data for the "label" rule, so the matching
	// field is unset for the entry it replaces
	value := []any{
		map[string]any{"name": "new-a", "label": "new-a"},
		map[string]any{"name": "new-b"},
	}
	err = view.Set(bag, "names", value, map[string]any{"kind": "managed"})
	c.Assert(err, IsNil)

	stored, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Check(stored, DeepEquals, []any{
		map[string]any{"kind": "managed", "name": "new-a", "label": "new-a"},
		map[string]any{"kind": "managed", "name": "new-b"},
	})
}

func (s *viewSuite) TestConstrainedListWriteRoundTrip(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "items[{n}]", "storage": "items[{n}][.kind={kind}]"},
				map[string]any{"request": "groups[{g}].items[{n}]", "storage": "groups[{g}].items[{n}][.kind={kind}]"},
				map[string]any{"request": "properties[{n}].props.{key}", "storage": "properties[{n}][.kind={kind}].props.{key}"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")
	keepA := map[string]any{"kind": "manual", "name": "keep-a"}
	keepB := map[string]any{"kind": "manual", "name": "keep-b"}
	old := map[string]any{"kind": "managed", "name": "old"}
	value := []any{
		map[string]any{"kind": "managed", "name": "new-a"},
		map[string]any{"kind": "managed", "name": "new-b"},
	}
	constraints := map[string]any{"kind": "managed"}

	for _, tc := range []struct {
		name        string
		request     string
		existing    []any
		value       []any
		expected    []any
		expectedErr string
	}{
		// old items match new ones 1-1
		{
			name:     "fill removed slots",
			request:  "items",
			existing: []any{keepA, old, keepB, old},
			value:    value,
			expected: []any{keepA, value[0], keepB, value[1]},
		},
		// more new items than old, so appended at the end
		{
			name:     "append extra after survivors",
			request:  "items",
			existing: []any{keepA, old, keepB},
			value:    value,
			expected: []any{keepA, value[0], keepB, value[1]},
		},
		// less new items than old, so the ones at the end are removed
		{
			name:     "remove unused slots",
			request:  "items",
			existing: []any{old, keepA, old, old, keepB, old},
			value:    value,
			expected: []any{value[0], keepA, value[1], keepB},
		},
		// no old values match constraint, append only
		{
			name:     "append",
			request:  "items",
			existing: []any{keepA, keepB},
			value:    value,
			expected: []any{keepA, keepB, value[0], value[1]},
		},
		// no old values at all, a new list is created
		{
			name:     "create",
			request:  "items",
			value:    value,
			expected: value,
		},
		// no existing data, nested list is created with constraint injected in value
		{
			name:     "create nested list with injected field",
			request:  "groups",
			value:    []any{map[string]any{"items": []any{map[string]any{"name": "new"}}}},
			expected: []any{map[string]any{"items": []any{map[string]any{"name": "new", "kind": "managed"}}}},
		},
		{
			name:    "preserve indexes across map keys",
			request: "properties",
			existing: []any{
				map[string]any{"kind": "managed", "props": map[string]any{"a": "old-a"}},
				map[string]any{"kind": "managed", "props": map[string]any{"b": "old-b"}},
			},
			value: []any{
				map[string]any{"props": map[string]any{"a": "new-a"}},
				map[string]any{"props": map[string]any{"b": "new-b"}},
			},
			expected: []any{
				map[string]any{"props": map[string]any{"a": "new-a"}},
				map[string]any{"props": map[string]any{"b": "new-b"}},
			},
		},
		// the value carries the filter field with a value that conflicts with the constraint
		{
			name:        "constraint conflicts with value",
			request:     "items",
			existing:    []any{old},
			value:       []any{map[string]any{"kind": "manual", "name": "conflict"}},
			expectedErr: `cannot write field "kind": existing value conflicts with constraint "kind"`,
		},
	} {
		cmt := Commentf("%s", tc.name)
		bag := confdb.NewJSONDatabag()
		if tc.existing != nil {
			c.Assert(bag.Set(parsePath(c, tc.request), tc.existing), IsNil, cmt)
		}
		err = view.Set(bag, tc.request, tc.value, constraints)
		if tc.expectedErr != "" {
			c.Assert(err, ErrorMatches, tc.expectedErr, cmt)
			continue
		}
		c.Assert(err, IsNil, cmt)

		// reading the same path with no constraints returns the full stored value
		got, err := view.Get(bag, tc.request, nil, confdb.AdminAccess)
		c.Assert(err, IsNil, cmt)
		c.Check(got, DeepEquals, tc.expected, cmt)
	}
}

func (s *viewSuite) TestConstrainedNestedListWrite(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{
					"request": "groups[{g}].items[{n}]",
					"storage": "groups[{g}][.kind={kind}].items[{n}][.kind={kind}]",
				},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")
	bag := confdb.NewJSONDatabag()

	err = bag.Set(parsePath(c, "groups"), []any{
		map[string]any{
			"kind":  "manual",
			"items": []any{map[string]any{"kind": "managed", "name": "keep-group"}},
		},
		map[string]any{
			"kind": "managed",
			"items": []any{
				map[string]any{"kind": "manual", "name": "keep-item"},
				map[string]any{"kind": "managed", "name": "old"},
				map[string]any{"kind": "manual", "name": "keep-item"},
			},
		},
	})
	c.Assert(err, IsNil)

	// Input indexes 0 and 0 must target the selected stored indexes 3 and 2.
	value := []any{map[string]any{"items": []any{map[string]any{"name": "new"}}}}
	err = view.Set(bag, "groups", value, map[string]any{"kind": "managed"})
	c.Assert(err, IsNil)

	stored, err := bag.Get(parsePath(c, "groups"), nil)
	c.Assert(err, IsNil)
	c.Check(stored, DeepEquals, []any{
		map[string]any{
			"kind":  "manual",
			"items": []any{map[string]any{"kind": "managed", "name": "keep-group"}},
		},
		map[string]any{
			"kind": "managed",
			"items": []any{
				map[string]any{"kind": "manual", "name": "keep-item"},
				map[string]any{"kind": "managed", "name": "new"},
				map[string]any{"kind": "manual", "name": "keep-item"},
			},
		},
	})
}

func (s *viewSuite) TestConstrainedListWriteFieldOnly(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "names[{n}]", "storage": "items[{n}][.kind={kind}].name"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")
	constraints := map[string]any{"kind": "managed"}
	keep := map[string]any{"kind": "manual", "name": "keep"}

	for _, tc := range []struct {
		name     string
		existing []any
		value    []any
		expected []any
	}{
		{
			name:     "create missing field",
			existing: []any{keep, map[string]any{"kind": "managed", "id": "preserve"}},
			value:    []any{"new"},
			expected: []any{"keep", "new"},
		},
		{
			name:     "append excess value",
			existing: []any{map[string]any{"kind": "managed", "name": "old"}, keep},
			value:    []any{"new-a", "new-b"},
			expected: []any{"new-a", "keep", "new-b"},
		},
		{
			name:     "append without matches",
			existing: []any{keep},
			value:    []any{"new"},
			expected: []any{"keep", "new"},
		},
		{
			name:     "create missing list",
			value:    []any{"new"},
			expected: []any{"new"},
		},
		{
			name:     "replace matched fields",
			existing: []any{keep, map[string]any{"kind": "managed", "name": "old-a", "id": "a"}, keep, map[string]any{"kind": "managed", "name": "old-b", "id": "b"}},
			value:    []any{"new-a", "new-b"},
			expected: []any{"keep", "new-a", "keep", "new-b"},
		},
		{
			name:     "remove field from unmatched slot",
			existing: []any{map[string]any{"kind": "managed", "name": "old-a", "id": "a"}, keep, map[string]any{"kind": "managed", "name": "old-b", "id": "b"}},
			value:    []any{"new-a"},
			expected: []any{"new-a", "keep", nil},
		},
	} {
		cmt := Commentf("%s", tc.name)
		bag := confdb.NewJSONDatabag()
		if tc.existing != nil {
			c.Assert(bag.Set(parsePath(c, "items"), tc.existing), IsNil, cmt)
		}
		err = view.Set(bag, "names", tc.value, constraints)
		c.Assert(err, IsNil, cmt)

		// reading with no constraints returns the field values in storage order,
		// with a null for entries that have no such field
		got, err := view.Get(bag, "names", nil, confdb.AdminAccess)
		c.Assert(err, IsNil, cmt)
		c.Check(got, DeepEquals, tc.expected, cmt)
	}
}

func (s *viewSuite) TestConstrainedWriteExpandsInjectedFields(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "items[{n}]", "storage": "items[{n}][.kind={kind}]"},
				map[string]any{"request": "items[{n}].kind", "storage": "items[{n}][.kind={kind}].label"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")
	bag := confdb.NewJSONDatabag()
	err = bag.Set(parsePath(c, "items"), []any{map[string]any{"kind": "managed", "name": "old", "label": "old"}})
	c.Assert(err, IsNil)

	// the kind isn't passed as a value, but Set() injects it there given otherwise
	// the constraint write's value wouldn't match its own constraints
	value := []any{map[string]any{"name": "new"}}
	err = view.Set(bag, "items", value, map[string]any{"kind": "managed"})
	c.Assert(err, IsNil)

	stored, err := bag.Get(parsePath(c, "items"), nil)
	c.Assert(err, IsNil)
	c.Check(stored, DeepEquals, []any{map[string]any{"kind": "managed", "name": "new", "label": "managed"}})
}

func (s *viewSuite) TestConstrainedWriteMixedRemovals(c *C) {
	views := map[string]any{
		"test": map[string]any{
			"parameters": map[string]any{"kind": map[string]any{}},
			"rules": []any{
				map[string]any{"request": "config.objects[{n}]", "storage": "items[{n}][.kind={kind}]"},
				map[string]any{"request": "config.labels[{n}]", "storage": "items[{n}][.kind={kind}].label"},
				map[string]any{"request": "config.notes[{n}]", "storage": "items[{n}][.kind={kind}].note"},
				map[string]any{"request": "config.children[{n}].items[{m}]", "storage": "items[{n}][.kind={kind}].items[{m}]"},
			},
		},
	}
	schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
	c.Assert(err, IsNil)
	view := schema.View("test")

	for _, tc := range []struct {
		name     string
		existing []any
		value    map[string]any
		expected []any
	}{
		{
			name: "object replacement restores a removed field",
			existing: []any{
				map[string]any{"kind": "managed", "note": "old"},
			},
			// config.objects supplies a note but config.notes doesn't find a value
			// so issues a removal. Ops are ordered so the note is still preserved
			value: map[string]any{
				"objects": []any{map[string]any{"note": "preserve"}},
			},
			expected: []any{
				map[string]any{"kind": "managed", "note": "preserve"},
			},
		},
		{
			name: "descendant write preserves an entry but clears old fields",
			existing: []any{
				map[string]any{"kind": "managed", "other": "discard"},
				map[string]any{"kind": "managed", "other": "remove"},
			},
			value: map[string]any{
				"labels": []any{"new-label"},
			},
			expected: []any{
				map[string]any{"kind": "managed", "label": "new-label"},
			},
		},
		{
			name: "ancestor replacement preserves a child selected for removal",
			existing: []any{
				map[string]any{
					"kind": "managed",
					"items": []any{
						map[string]any{"name": "old-0"},
						map[string]any{"name": "old-1"},
					},
				},
			},
			value: map[string]any{
				"objects": []any{
					map[string]any{"items": []any{
						map[string]any{"name": "replacement-0"},
						map[string]any{"name": "replacement-1"},
					}},
				},
				"children": []any{
					map[string]any{"items": []any{map[string]any{"name": "child-0"}}},
				},
			},
			expected: []any{
				map[string]any{
					"kind": "managed",
					"items": []any{
						map[string]any{"name": "child-0"},
						map[string]any{"name": "replacement-1"},
					},
				},
			},
		},
	} {
		cmt := Commentf("%s", tc.name)
		bag := confdb.NewJSONDatabag()
		c.Assert(bag.Set(parsePath(c, "items"), tc.existing), IsNil, cmt)

		err := view.Set(bag, "config", tc.value, map[string]any{"kind": "managed"})
		c.Assert(err, IsNil, cmt)

		stored, err := bag.Get(parsePath(c, "items"), nil)
		c.Assert(err, IsNil, cmt)
		c.Check(stored, DeepEquals, tc.expected, cmt)
	}
}

func (s *viewSuite) TestConstrainedListWriteDescendantFilters(c *C) {
	for _, tc := range []struct {
		name     string
		rules    []any
		existing []any
		value    []any
		expected []any
	}{
		{
			name: "create property keys in existing entry",
			rules: []any{
				map[string]any{"request": "names[{n}].props.{key}", "storage": "items[{n}][.kind={kind}].props.{key}"},
			},
			existing: []any{
				map[string]any{"kind": "manual", "id": "keep"},
				map[string]any{"kind": "managed", "id": "preserve"},
			},
			value: []any{map[string]any{"props": map[string]any{"a": "new"}}},
			expected: []any{
				map[string]any{"kind": "manual", "id": "keep"},
				map[string]any{"kind": "managed", "id": "preserve", "props": map[string]any{"a": "new"}},
			},
		},
		{
			name: "create missing descendant field",
			rules: []any{
				map[string]any{"request": "names[{n}]", "storage": "items[{n}].sub[.kind={kind}].name"},
			},
			existing: []any{
				map[string]any{"sub": map[string]any{"kind": "manual", "name": "keep"}},
				map[string]any{"sub": map[string]any{"kind": "managed", "id": "preserve"}},
			},
			value: []any{"new"},
			expected: []any{
				map[string]any{"sub": map[string]any{"kind": "manual", "name": "keep"}},
				map[string]any{"sub": map[string]any{"kind": "managed", "id": "preserve", "name": "new"}},
			},
		},
		{
			name: "matching descendants share one list position",
			rules: []any{
				map[string]any{"request": "names[{n}].{key}", "storage": "items[{n}].children.{key}[.kind={kind}].name"},
			},
			existing: []any{
				map[string]any{"children": map[string]any{
					"a": map[string]any{"kind": "managed", "name": "old-a"},
					"b": map[string]any{"kind": "managed", "name": "old-b"},
				}},
				map[string]any{"children": map[string]any{
					"a": map[string]any{"kind": "managed", "name": "old-c"},
					"b": map[string]any{"kind": "managed", "name": "old-d"},
				}},
			},
			value: []any{
				map[string]any{"a": "new-a", "b": "new-b"},
				map[string]any{"a": "new-c", "b": "new-d"},
			},
			expected: []any{
				map[string]any{"children": map[string]any{
					"a": map[string]any{"kind": "managed", "name": "new-a"},
					"b": map[string]any{"kind": "managed", "name": "new-b"},
				}},
				map[string]any{"children": map[string]any{
					"a": map[string]any{"kind": "managed", "name": "new-c"},
					"b": map[string]any{"kind": "managed", "name": "new-d"},
				}},
			},
		},
		{
			name: "preserve omitted field under unmatched key",
			rules: []any{
				map[string]any{"request": "names[{n}].{key}.name", "storage": "items[{n}].{key}[.kind={kind}].name"},
				map[string]any{"request": "names[{n}].{key}.note", "storage": "notes[{n}].{key}.note"},
			},
			existing: []any{map[string]any{
				"a": map[string]any{"kind": "managed", "name": "old"},
				"b": map[string]any{"kind": "manual", "name": "keep"},
			}},
			value: []any{map[string]any{
				"a": map[string]any{"name": "new"},
				"b": map[string]any{"note": "a note"},
			}},
			expected: []any{map[string]any{
				"a": map[string]any{"kind": "managed", "name": "new"},
				"b": map[string]any{"kind": "manual", "name": "keep"},
			}},
		},
	} {
		cmt := Commentf("%s", tc.name)
		views := map[string]any{
			"test": map[string]any{
				"parameters": map[string]any{"kind": map[string]any{}},
				"rules":      tc.rules,
			},
		}
		schema, err := confdb.NewSchema("acc", "test", views, confdb.NewJSONSchema())
		c.Assert(err, IsNil, cmt)
		bag := confdb.NewJSONDatabag()
		c.Assert(bag.Set(parsePath(c, "items"), tc.existing), IsNil, cmt)

		err = schema.View("test").Set(bag, "names", tc.value, map[string]any{"kind": "managed"})
		c.Assert(err, IsNil, cmt)

		stored, err := bag.Get(parsePath(c, "items"), nil)
		c.Assert(err, IsNil, cmt)
		c.Check(stored, DeepEquals, tc.expected, cmt)
	}
}
