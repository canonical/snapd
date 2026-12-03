// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2022-2025 Canonical Ltd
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

package confdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/snapcore/snapd/i18n"
	"github.com/snapcore/snapd/jsonutil"
	"github.com/snapcore/snapd/strutil"
)

type accessType int

const (
	readWrite accessType = iota
	read
	write
)

var accessTypeStrings = []string{"read-write", "read", "write"}

func newAccessType(access string) (accessType, error) {
	// default to read-write access
	if access == "" {
		access = "read-write"
	}

	for i, accessStr := range accessTypeStrings {
		if accessStr == access {
			return accessType(i), nil
		}
	}

	return readWrite, fmt.Errorf("expected 'access' to be either %s or empty but was %q", strutil.Quoted(accessTypeStrings), access)
}

type NoDataError struct {
	requests []string
	view     string
}

func (e *NoDataError) Is(err error) bool {
	_, ok := err.(*NoDataError)
	return ok
}

func (e *NoDataError) Error() string {
	var reqStr string
	switch len(e.requests) {
	case 0:
		// leave empty, so the message reflects the whole view
	case 1:
		reqStr = fmt.Sprintf(i18n.G(" %q through"), e.requests[0])
	default:
		reqStr = fmt.Sprintf(i18n.G(" %s through"), strutil.Quoted(e.requests))
	}

	return fmt.Sprintf(i18n.G("cannot get%s %s: no data"), reqStr, e.view)
}

func NewNoDataError(view *View, requests []string) *NoDataError {
	return &NoDataError{
		requests: requests,
		view:     view.ID(),
	}
}

type NoMatchError struct {
	operation string
	requests  []string
	view      string
}

func (e *NoMatchError) Is(err error) bool {
	_, ok := err.(*NoMatchError)
	return ok
}

func (e *NoMatchError) Error() string {
	var reqStr string
	switch len(e.requests) {
	case 1:
		reqStr = "\"" + e.requests[0] + "\""
	default:
		reqStr = strutil.Quoted(e.requests)
	}

	return fmt.Sprintf(i18n.G("cannot %s %s through %s: no matching rule"), e.operation, reqStr, e.view)
}

func NewNoMatchError(view *View, operation string, requests []string) *NoMatchError {
	return &NoMatchError{
		operation: operation,
		requests:  requests,
		view:      view.ID(),
	}
}

type UnmatchedConstraintsError struct {
	view        string
	requests    []string
	constraints []string
	operation   string
}

func (e *UnmatchedConstraintsError) Error() string {
	var requestsStr string
	if (len(e.requests) == 1 && e.requests[0] != "") || len(e.requests) > 1 {
		requestsStr = fmt.Sprintf(i18n.G(" %s through"), strutil.Quoted(e.requests))
	}
	var constraintsStr string
	if len(e.constraints) > 1 {
		constraintsStr = i18n.G("constraints ")
	} else {
		constraintsStr = i18n.G("constraint ")
	}
	constraintsStr += strutil.Quoted(e.constraints)
	return fmt.Sprintf(i18n.G("cannot %s%s %s: no placeholder for %s"), e.operation, requestsStr, e.view, constraintsStr)
}

func (e *UnmatchedConstraintsError) Is(err error) bool {
	_, ok := err.(*UnmatchedConstraintsError)
	return ok
}

func newUnmatchedConstraintsError(view *View, op string, requests, constraints []string) *UnmatchedConstraintsError {
	return &UnmatchedConstraintsError{
		view:        view.ID(),
		requests:    requests,
		constraints: constraints,
		operation:   op,
	}
}

type BadRequestError struct {
	viewID    string
	operation string
	request   string
	cause     string
}

func (e *BadRequestError) Error() string {
	var reqStr string
	if e.request != "" {
		reqStr = "\"" + e.request + "\""
	} else {
		reqStr = i18n.G("empty path")
	}

	var causeSuffix string
	if e.cause != "" {
		causeSuffix = ": " + e.cause
	}
	return fmt.Sprintf(i18n.G("cannot %s %s through confdb view %s%s"), e.operation, reqStr, e.viewID, causeSuffix)
}

func (e *BadRequestError) Is(err error) bool {
	_, ok := err.(*BadRequestError)
	return ok
}

func badRequestErrorFrom(v *View, operation, request, msg string) *BadRequestError {
	return &BadRequestError{
		viewID:    v.ID(),
		operation: operation,
		request:   request,
		cause:     msg,
	}
}

// errNoMatchingEntry is returned when a constrained write selects no existing
// object to replace.
var errNoMatchingEntry = errors.New("no matching entry to replace")

type UnauthorizedAccessError struct {
	viewID    string
	operation string
	request   string
}

func (e *UnauthorizedAccessError) Is(err error) bool {
	_, ok := err.(*UnauthorizedAccessError)
	return ok
}

func (e *UnauthorizedAccessError) Error() string {
	if e.request != "" {
		return fmt.Sprintf("cannot %s %q through %s: unauthorized access", e.operation, e.request, e.viewID)
	}
	return fmt.Sprintf("cannot %s through %s: unauthorized access", e.operation, e.viewID)
}

// Databag controls access to the confdb data storage.
type Databag interface {
	Get(path []Accessor, constraints map[string]any) (any, error)
	Set(path []Accessor, value any) error
	Unset(path []Accessor) error
	Data() ([]byte, error)

	// PruneEmpty removes every empty map or list in the databag.
	PruneEmpty() error

	// ResolveRemoval selects concrete existing paths for removal, applying the
	// constraints. Any paths that cannot be followed in the data are omitted.
	ResolveRemoval(path []Accessor, constraints map[string]any) ([][]Accessor, error)

	// ResolveWrite selects write destinations, including eligible list entries
	// with missing fields. Returned paths are concrete up to the second index
	// placeholder (see adjustListWrites for why we resolve paths one list index at a time).
	ResolveWrite(path []Accessor, constraints map[string]any) ([][]Accessor, error)
}

type Visibility uint

const (
	DefaultVisibility Visibility = iota
	SecretVisibility
)

// DatabagSchema takes in data from the Databag and validates that it's valid
// and could be committed.
type DatabagSchema interface {
	// Validate checks that the data conforms to the schema.
	Validate(data []byte) error

	// SchemaAt returns the schemas (e.g., string, int, etc) that may be at the
	// provided path. If the path cannot be followed, an error is returned.
	SchemaAt(path []Accessor) ([]DatabagSchema, error)

	// Type returns the SchemaType corresponding to the Schema.
	Type() SchemaType

	// Ephemeral returns true if the data corresponding to this type should not be
	// saved by snapd.
	Ephemeral() bool

	// NestedEphemeral returns true if the type or any of its nested types are
	// ephemeral.
	NestedEphemeral() bool

	// Visibility returns the visibility defined explicitly with this data corresponding to this type
	Visibility() Visibility

	// NestedVisibility returns true if it or any of its nested types have the visibility in input
	NestedVisibility(Visibility) bool

	// PruneByVisibility prunes away any data in input that has a visibility in the visToPrune array in input.
	// It will only prune along the path, and once it reaches the end, it will prune everything that's left.
	// It will return error if:
	// - the data does not conform to the schema
	// - NoDataError - if the data does not contain data indicated by the path
	// - UnAuthorizedAccessError - if the path contains a schema with a visibility contained in the input array
	//     or if the end of the path contains an empty container due to its contents being pruned away
	PruneByVisibility(path []Accessor, visToPrune []Visibility, data []byte) (prunedData []byte, err error)
}

type SchemaType uint

func (v SchemaType) String() string {
	if int(v) >= len(typeStrings) {
		panic("unknown schema type")
	}

	return typeStrings[v]
}

const (
	Int SchemaType = iota
	Number
	String
	Bool
	Map
	Array
	Any
	Alt
)

var (
	typeStrings = [...]string{"int", "number", "string", "bool", "map", "array", "any", "alt"}

	ValidConfdbName = validSubkey
	ValidViewName   = validSubkey

	validSubkey           = regexp.MustCompile(fmt.Sprintf("^%s$", subkeyRegex))
	validIndexSubkey      = regexp.MustCompile(`^\[[0-9]+\]$`)
	validPlaceholder      = regexp.MustCompile(fmt.Sprintf("^{%s}$", subkeyRegex))
	validIndexPlaceholder = regexp.MustCompile(fmt.Sprintf("^\\[{%s}\\]$", subkeyRegex))
	// TODO: decide on what the format should be for aliases in schemas
	validAliasName = validSubkey
	subkeyRegex    = "[a-z](?:-?[a-z0-9])*"
)

// SchemaID identifies a confdb schema.
type SchemaID struct {
	// Account is the ID of the account that publishes the confdb schema.
	Account string
	// Name is the name of the confdb schema within the account namespace.
	Name string
}

// Schema holds a set of views that describe how the confdb can be accessed as
// well as a schema for the storage.
type Schema struct {
	Account       string
	Name          string
	DatabagSchema DatabagSchema
	views         map[string]*View
}

func (s *Schema) ID() SchemaID {
	return SchemaID{
		Account: s.Account,
		Name:    s.Name,
	}
}

// IsSystem returns true if the schema represents a system builtin confdb-schema.
func (s *Schema) IsSystem() bool {
	return s.Account == "system"
}

// GetViewsAffectedByPath returns all the views in the confdb schema that have
// visibility into a storage path.
func (s *Schema) GetViewsAffectedByPath(path []Accessor) []*View {
	var views []*View
	for _, view := range s.views {
		for _, rule := range view.rules {
			storage := make([]Accessor, 0, len(rule.storage))
			for _, acc := range rule.storage {
				storage = append(storage, acc)
			}

			if pathChangeAffects(path, storage) {
				views = append(views, view)
				break
			}
		}
	}

	return views
}

func pathChangeAffects(modified, affected []Accessor) bool {
	for i, affectedKey := range affected {
		if isPlaceholderAccessor(affectedKey) {
			continue
		}

		if len(modified) <= i {
			// 'affected' is a sub-path of 'modified' so changes to the latter may
			// affect the former (they also may not but we need to play it safe)
			return true
		}

		if modified[i].Type() != affectedKey.Type() || modified[i].Name() != affectedKey.Name() {
			return false
		}
	}

	// 'modified' is a sub-path of 'affected' so changes to the former are visible
	// to the latter
	return true
}

// NewSchema returns a new confdb schema with the specified views (and their
// rules) and storage schema.
func NewSchema(account string, dbSchemaName string, views map[string]any, schema DatabagSchema) (*Schema, error) {
	if len(views) == 0 {
		return nil, errors.New(`cannot define confdb schema: no views`)
	}

	dbSchema := &Schema{
		Account:       account,
		Name:          dbSchemaName,
		DatabagSchema: schema,
		views:         make(map[string]*View, len(views)),
	}

	for name, v := range views {
		if !ValidViewName.Match([]byte(name)) {
			return nil, fmt.Errorf("cannot define view %q: name must conform to %s", name, subkeyRegex)
		}

		viewMap, ok := v.(map[string]any)
		if !ok || len(viewMap) == 0 {
			return nil, fmt.Errorf("cannot define view %q: view must be non-empty map", name)
		}

		if summary, ok := viewMap["summary"]; ok {
			if _, ok = summary.(string); !ok {
				return nil, fmt.Errorf("cannot define view %q: view summary must be a string but got %T", name, summary)
			}
		}

		var params map[string]paramPresence
		if paramsRaw, ok := viewMap["parameters"]; ok {
			paramsMap, ok := paramsRaw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf(`cannot define view %q: expected optional "parameters" to be map but got %T`, name, paramsRaw)
			}

			var err error
			params, err = parseParameters(paramsMap)
			if err != nil {
				return nil, fmt.Errorf("cannot define view %q: %w", name, err)
			}
		}

		rules, ok := viewMap["rules"].([]any)
		if !ok || len(rules) == 0 {
			return nil, fmt.Errorf("cannot define view %q: view rules must be non-empty list", name)
		}

		view, err := newView(dbSchema, name, rules, params)
		if err != nil {
			return nil, fmt.Errorf("cannot define view %q: %w", name, err)
		}

		dbSchema.views[name] = view
	}

	return dbSchema, nil
}

type paramPresence uint8

const (
	optional paramPresence = iota
	requiredOnWrite
	requiredOnRead
	required
)

var presenceStrings = []string{"optional", "required-on-write", "required-on-read", "required"}

func (p paramPresence) String() string {
	if int(p) >= len(presenceStrings) {
		panic("unknown parameter presence")
	}
	return presenceStrings[p]
}

func newParamPresence(pres string) (paramPresence, error) {
	if pres == "" {
		pres = "optional"
	}

	for i, presStr := range presenceStrings {
		if presStr == pres {
			return paramPresence(i), nil
		}
	}

	presQuoted := strutil.Quoted(presenceStrings)
	return optional, fmt.Errorf(`expected "presence" to be one of %s or empty but was %q`, presQuoted, pres)
}

func parseParameters(params map[string]any) (map[string]paramPresence, error) {
	paramPresence := make(map[string]paramPresence, len(params))

	for param, attrsRaw := range params {
		attrs, ok := attrsRaw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid parameter %q: expected map of strings but got %T", param, attrsRaw)
		}

		var presenceStr string
		if presenceRaw, ok := attrs["presence"]; ok {
			presenceStr, ok = presenceRaw.(string)
			if !ok {
				return nil, fmt.Errorf("invalid parameter %q: expected presence to be string but got %T", param, presenceRaw)
			}
		}

		presence, err := newParamPresence(presenceStr)
		if err != nil {
			return nil, fmt.Errorf("invalid parameter %q: %v", param, err)
		}

		paramPresence[param] = presence
	}

	return paramPresence, nil
}

func newView(schema *Schema, name string, viewRules []any, paramPresence map[string]paramPresence) (*View, error) {
	view := &View{
		Name:   name,
		rules:  make([]viewRule, 0, len(viewRules)),
		schema: schema,
		params: paramPresence,
	}

	for _, ruleRaw := range viewRules {
		rules, err := parseRule(nil, ruleRaw)
		if err != nil {
			return nil, err
		}

		view.rules = append(view.rules, rules...)
	}

	readRequests := make(map[string]bool)
	for _, rule := range view.rules {
		switch rule.access {
		case read, readWrite:
			if readRequests[rule.originalRequest] {
				return nil, fmt.Errorf(`cannot have several reading rules with the same "request" field`)
			}

			readRequests[rule.originalRequest] = true
		}
	}

	pathToRules := make(map[string][]viewRule)
	for _, rule := range view.rules {
		// check that the rules matching a given request can be satisfied with some
		// data type (otherwise, no data can ever be written there)
		path := rule.originalRequest
		pathToRules[path] = append(pathToRules[path], rule)

		// check the field filters in the last accessor against the schema
		if rule.storage[len(rule.storage)-1].FieldFilters() != nil {
			schemaAlts, err := schema.DatabagSchema.SchemaAt(rule.storage)
			if err != nil {
				return nil, err
			}

			for _, schema := range schemaAlts {
				if schema.Type() != Map && schema.Type() != Any {
					return nil, fmt.Errorf("field filters can only be applied to maps but schema at %s expects %s", rule.originalStorage, schema.Type())
				}
			}
		}

		// check field filters in the remaining accessors are consistent with the rest
		// of the path (i.e., if there's a field filter then the next accessor
		// must be key accessor)
		for i, acc := range rule.storage[1:] {
			if rule.storage[i].FieldFilters() != nil && acc.Type() != MapKeyType && acc.Type() != KeyPlaceholderType {
				return nil, fmt.Errorf("can only apply field filters to maps but %q expects list after filters", rule.originalStorage)
			}

			// if a field can be constrained then it can't be a non-scalar
			_, hasFilter := rule.storage[i].FieldFilters()[acc.Name()]
			if hasFilter && acc.Type() == MapKeyType && i+2 < len(rule.storage) {
				return nil, fmt.Errorf("storage path %q cannot access below filtered field %q: constraint values must be scalars", rule.originalStorage, acc.Name())
			}
		}

		params := getFilterParams(rule)
		for _, param := range params {
			if _, ok := paramPresence[param]; !ok {
				return nil, fmt.Errorf(`filter parameter %q must be declared in "parameters" stanza`, param)
			}
		}
	}

	for _, rules := range pathToRules {
		// this also implicitly checks that the paths are consistent with the schema.
		// For instance, if the schema expects foo.bar to be a boolean, the path
		// "foo.bar.baz" would fail because it cannot key a boolean
		if err := checkSchemaMismatch(schema.DatabagSchema, rules); err != nil {
			return nil, err
		}
	}

	if err := checkFilteredPathConsistency(view.rules); err != nil {
		return nil, err
	}

	return view, nil
}

// checkFilteredPathConsistency checks that rules which allow the same operation
// and have overlapping request and storage paths use the same filters. Otherwise,
// an operation could match both filtered and unfiltered paths.
func checkFilteredPathConsistency(rules []viewRule) error {
	for i, rule := range rules {
		for _, other := range rules[i+1:] {
			// Reads are merged into the same result wrapped in the unmatched suffix as
			// a namespace, so paths that completely overlap (i.e., they'll be in the
			// same namespace) need to be filtered in the same way. Otherwise, data
			// filtered out in one path is merged back in by another one.
			requestsOverlap := rule.isReadable() && other.isReadable() &&
				pathsOverlap(rule.request, other.request)

			// Writes match on shared prefixes, so rules with mismatched filters could
			// set/remove data through path but not another.
			requestsOverlap = requestsOverlap || (rule.isWriteable() && other.isWriteable() &&
				commonPrefix(rule.request, other.request))

			if requestsOverlap && !storagePathsHaveConsistentFilters(rule.storage, other.storage) {
				return fmt.Errorf("storage paths %q and %q access overlapping data with different field filters", rule.originalStorage, other.originalStorage)
			}
		}
	}
	return nil
}

// storagePathsHaveConsistentFilters returns true if two storage paths either
// cover distinct data or apply the same filters to the data they can both cover.
func storagePathsHaveConsistentFilters(left, right []Accessor) bool {
	if !pathsOverlap(left, right) {
		return true
	}

	commonLength := int(math.Min(float64(len(left)), float64(len(right))))
	for i := 0; i < commonLength; i++ {
		leftAcc, rightAcc := left[i], right[i]
		if !equalFieldFilters(leftAcc.FieldFilters(), rightAcc.FieldFilters()) {
			return false
		}
	}

	// if the longer path has any filters beyond its "equivalent prefix" then we
	// need to fail, as the short one would read unfiltered data
	longer := left
	if len(right) > len(left) {
		longer = right
	}
	for _, acc := range longer[commonLength:] {
		if len(acc.FieldFilters()) != 0 {
			return false
		}
	}
	return true
}

// pathsOverlap reports whether two paths can cover the same data. A path that
// is a prefix of the other overlaps it.
func pathsOverlap[T Accessor](left, right []T) bool {
	minLen := int(math.Min(float64(len(left)), float64(len(right))))
	for i := 0; i < minLen; i++ {
		leftAcc, rightAcc := left[i], right[i]

		// TODO: this is overly broad because it doesn't account for placeholder
		// bindings made during the request matching. It's possible for the requests
		// to be common because a placeholder can match a literal, but in that case,
		// at this point that placeholder should be considered to have a literal value.
		if accessorContainerType(leftAcc) != accessorContainerType(rightAcc) ||
			(!isPlaceholderAccessor(leftAcc) && !isPlaceholderAccessor(rightAcc) &&
				leftAcc.Name() != rightAcc.Name()) {
			return false
		}
	}
	return true
}

// commonPrefix returns true if the two accessors share a common prefix.
func commonPrefix[T Accessor](left, right []T) bool {
	return len(left) > 0 && len(right) > 0 && pathsOverlap(left[:1], right[:1])
}

func equalFieldFilters(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func accessorContainerType(acc Accessor) AccessorType {
	if acc.Type() == KeyPlaceholderType {
		return MapKeyType
	}
	if acc.Type() == IndexPlaceholderType {
		return ListIndexType
	}
	return acc.Type()
}

func isPlaceholderAccessor(acc Accessor) bool {
	return acc.Type() == KeyPlaceholderType || acc.Type() == IndexPlaceholderType
}

func getFilterParams(rule viewRule) []string {
	// filter duplicates
	params := make(map[string]struct{})

	for _, acc := range rule.storage {
		for _, param := range acc.FieldFilters() {
			params[param] = struct{}{}
		}
	}

	return keys(params)
}

// TODO:GOVERSION: use maps.Keys once on go 1.23
func keys[K comparable, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func parseRule(parent *viewRule, ruleRaw any) ([]viewRule, error) {
	ruleMap, ok := ruleRaw.(map[string]any)
	if !ok {
		return nil, errors.New("each view rule should be a map")
	}

	storageRaw, ok := ruleMap["storage"]
	if !ok || storageRaw == "" {
		return nil, errors.New(`view rules must have a "storage" field`)
	}

	storage, ok := storageRaw.(string)
	if !ok {
		return nil, errors.New(`"storage" must be a string`)
	}

	requestRaw, ok := ruleMap["request"]
	if !ok {
		// if omitted the "request" field defaults to the same as the "storage"
		requestRaw = storage
	} else if requestRaw == "" {
		return nil, errors.New(`view rules' "request" field must be non-empty, if it exists`)
	}

	request, ok := requestRaw.(string)
	if !ok {
		return nil, errors.New(`"request" must be a string`)
	}

	var access accessType
	// content sub-rules are shorthands for paths that include the parent's path
	if parent != nil {
		if request[0] != '[' {
			request = "." + request
		}
		request = parent.originalRequest + request

		if storage[0] != '[' {
			storage = "." + storage
		}
		storage = parent.originalStorage + storage
		access = parent.access
	}

	reqAccessors, storageAccessors, err := validateRequestStoragePair(request, storage)
	if err != nil {
		return nil, err
	}

	accessRaw, ok := ruleMap["access"]
	if ok {
		if parent != nil {
			// overriding parent "access" in sub-rules creates odd situations e.g., if the
			// parent is read-write (default) and the nested rule is write, it would be readable
			// through the parent anyway (having a nested read-only rule would be similarly odd).
			// We might relax this check in the case where the parent has no explicit "access", which
			// would require a format bump to the confdb-schema assertion
			return nil, errors.New(`cannot override "access" in nested "content" rule: "content" rules inherit parent "access"`)
		}

		accessStr, ok := accessRaw.(string)
		if !ok {
			return nil, errors.New(`"access" must be a string`)
		}

		access, err = newAccessType(accessStr)
		if err != nil {
			return nil, fmt.Errorf("cannot create view rule: %w", err)
		}
	}

	requestMatchers := make([]requestMatcher, 0, len(reqAccessors))
	for _, acc := range reqAccessors {
		matcher, ok := acc.(requestMatcher)
		if !ok {
			return nil, fmt.Errorf("internal error: cannot convert accessor into requestMatcher")
		}
		requestMatchers = append(requestMatchers, matcher)
	}

	rule := viewRule{
		originalRequest: request,
		originalStorage: storage,
		request:         requestMatchers,
		storage:         storageAccessors,
		access:          access,
	}

	rules := []viewRule{rule}
	if contentRaw, ok := ruleMap["content"]; ok {
		contentRulesRaw, ok := contentRaw.([]any)
		if !ok || len(contentRulesRaw) == 0 {
			return nil, fmt.Errorf(`"content" must be a non-empty list`)
		}

		for _, contentRule := range contentRulesRaw {
			nestedRules, err := parseRule(&rule, contentRule)
			if err != nil {
				return nil, err
			}

			rules = append(rules, nestedRules...)
		}
	}

	return rules, nil
}

// validateRequestStoragePair checks that:
//   - request and storage are composed of valid subkeys (see: validateViewDottedPath)
//   - all placeholders in a request are in the storage and vice-versa
//   - names used for index placeholders are not used for key placeholders and vice-versa
//
// If the validation succeeds, it returns lists of typed representations of each
// path.
func validateRequestStoragePair(request, storage string) (reqAccessors []Accessor, storageAccessors []Accessor, err error) {
	opts := ParseOptions{AllowPlaceholders: true, ForbidIndexes: true}
	reqAccessors, err = ParsePathIntoAccessors(request, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid request %q: %w", request, err)
	}

	storageAccessors, err = ParsePathIntoAccessors(storage, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid storage %q: %w", storage, err)
	}

	reqKeyVars, err := countAccessorsOfType(reqAccessors, KeyPlaceholderType)
	if err != nil {
		return nil, nil, err
	}

	storageKeyVars, err := countAccessorsOfType(storageAccessors, KeyPlaceholderType)
	if err != nil {
		return nil, nil, err
	}

	// check that the request and storage key placeholders match
	err = checkForMatchingPlaceholders(request, storage, reqKeyVars, storageKeyVars)
	if err != nil {
		return nil, nil, err
	}

	// check that the request and storage list index placeholders match
	reqIndexVars, err := countAccessorsOfType(reqAccessors, IndexPlaceholderType)
	if err != nil {
		return nil, nil, err
	}

	storageIndexVars, err := countAccessorsOfType(storageAccessors, IndexPlaceholderType)
	if err != nil {
		return nil, nil, err
	}

	err = checkForMatchingPlaceholders(request, storage, reqIndexVars, storageIndexVars)
	if err != nil {
		return nil, nil, err
	}

	// check that there are no key and index placeholders with the same name.
	// technically, this would work (there's no ambiguity because no value matches
	// both a key and an index) but it could make view paths very confusing
	for name := range reqKeyVars {
		if _, ok := reqIndexVars[name]; ok {
			return nil, nil, fmt.Errorf("cannot use same name %q for key and index placeholder: %s", name, request)
		}
	}

	return reqAccessors, storageAccessors, nil
}

// check that placeholders used in a request path are accounted in the storage
// path (and vice-versa) and that we don't use them to mean more than one thing
func checkForMatchingPlaceholders(request, storage string, reqPlaceholders, storagePlaceholders map[string]int) error {
	if len(reqPlaceholders) != len(storagePlaceholders) {
		return fmt.Errorf("request %q and storage %q have mismatched placeholders", request, storage)
	}

	for name, count := range reqPlaceholders {
		if count != 1 {
			return fmt.Errorf("request cannot have more than one placeholder with the same name %q: %s",
				name, request)
		}

		if storagePlaceholders[name] == 0 {
			return fmt.Errorf("placeholder %q from request %q is absent from storage %q",
				name, request, storage)
		}
	}
	return nil
}

type ParseOptions struct {
	// AllowPlaceholders allows the path to have placeholders. Input paths supplied
	// by the user are not expected to have them.
	AllowPlaceholders bool
	// ForbidIndexes forbids the path from containing a literal index (e.g., [1]).
	// Unlike user supplied paths, paths specified in confdb-schemas can only have
	// index placeholders, never index literals.
	ForbidIndexes bool
	// AllowPathSuffix allows the parsed path to be a suffix of a regular path.
	// The parsing won't reject paths not starting with a map key.
	AllowPathSuffix bool
}

// ParsePathIntoAccessors validates that the path is composed of (some of these
// may be disabled depending on the options passed):
//   - composed of non-empty, dot or bracket separated subkeys with optional
//     placeholders (e.g., foo.{bar}, a[{n}].bar), if allowed by the validationOptions
//   - non-placeholder subkeys are made up of lowercase alphanumeric ASCII characters,
//     optionally with dashes between alphanumeric characters (e.g., "a-b-c")
//   - placeholder subkeys are composed of non-placeholder subkeys wrapped in curly brackets
//   - bracketed subkeys that aren't placeholders can only contain integers
//
// If the validation succeeds, it returns an []accessor which contains typed
// representations of each type of subkey (e.g., key placeholder, index, etc).
func ParsePathIntoAccessors(path string, opts ParseOptions) ([]Accessor, error) {
	if path == "" {
		return nil, nil
	}

	pathParts, err := splitViewPath(path, opts)
	if err != nil {
		return nil, err
	}

	accessors := make([]Accessor, 0, len(pathParts))
	for _, part := range pathParts {
		// TODO: check field filters against parameters, when we add those
		subkey := part.key
		isKey := validSubkey.MatchString(subkey)
		isIndex := validIndexSubkey.MatchString(subkey)
		isKeyPlaceholder := validPlaceholder.MatchString(subkey)
		isIndexPlaceholder := validIndexPlaceholder.MatchString(subkey)

		for field, filter := range part.filters {
			if !validSubkey.Match([]byte(field)) || !validSubkey.Match([]byte(filter)) {
				return nil, fmt.Errorf("invalid field filter [.%s={%s}]: both field and placeholder name must conform to %s", field, filter, validSubkey.String())
			}
		}

		switch {
		case isKey:
			accessors = append(accessors, newKey(subkey, part.filters))
		case isIndex:
			if opts.ForbidIndexes {
				return nil, fmt.Errorf("invalid subkey %q: view paths cannot have literal indexes (only index placeholders)", subkey)
			}
			index := strings.TrimLeft(subkey[1:len(subkey)-1], "0")
			if index == "" {
				index = "0"
			}
			accessors = append(accessors, newIndex(index, part.filters))

		case !opts.AllowPlaceholders:
			// user supplied paths cannot contain placeholders
			var errSuffix string
			if isKeyPlaceholder || isIndexPlaceholder {
				errSuffix = ": path only supports literal keys and indexes"
			}
			return nil, fmt.Errorf("invalid subkey %q%s", subkey, errSuffix)

		case isKeyPlaceholder:
			accessors = append(accessors, newKeyPlaceholder(subkey[1:len(subkey)-1], part.filters))
		case isIndexPlaceholder:
			accessors = append(accessors, newIndexPlaceholder(subkey[2:len(subkey)-2], part.filters))
		default:
			return nil, fmt.Errorf("subkey %q must conform to base format %q", subkey, subkeyRegex)
		}
	}

	return accessors, nil
}

type AccessorType uint8

const (
	MapKeyType AccessorType = iota
	ListIndexType
	KeyPlaceholderType
	IndexPlaceholderType
)

type Accessor interface {
	// Name returns the value of the path sub-key excluding any separators (dots
	// or brackets), both for literal and placeholders.
	Name() string

	// Access returns the value of the sub-key wrapped in any separators or brackets
	// the type may require to be composed into a path.
	Access() string

	// Type returns a type that represents the kind of path sub-key the accessor is.
	Type() AccessorType

	// FieldFilters returns a mapping of field names to filters to which
	// constraints may be applied.
	FieldFilters() map[string]string
}

// subKey holds information about a piece split out of a path, including the
// actual path part and any field filters attached to it.
type subKey struct {
	key     string
	filters map[string]string
}

func splitViewPath(path string, opts ParseOptions) ([]subKey, error) {
	var subkeys []subKey
	var rawFilters map[string]string
	var expectFilterOrEnd bool
	sb := &strings.Builder{}

	finishSubkey := func() error {
		if sb.Len() == 0 {
			if len(subkeys) == 0 && opts.AllowPathSuffix {
				// we may be parsing a suffix of a path 'foo[2].bar' so allow a path to
				// start with a separator '[2].bar'
				return nil
			}
			return errors.New("cannot have empty subkeys")
		}
		subkeys = append(subkeys, subKey{
			key:     sb.String(),
			filters: rawFilters,
		})

		sb.Reset()
		rawFilters = nil
		expectFilterOrEnd = false
		return nil
	}

	pathBytes := bytes.NewBufferString(path)
	for pathBytes.Len() > 0 {
		// ReadRune can only return EOF errors and we already checked Len() so the
		// error can be safely ignored here
		char, n, _ := pathBytes.ReadRune()
		if char == utf8.RuneError && n == 1 {
			return nil, fmt.Errorf("non UTF-8 character")
		}

		switch char {
		case '.':
			if err := finishSubkey(); err != nil {
				return nil, err
			}

		case '[':
			if pathBytes.Len() == 0 {
				return nil, fmt.Errorf(`invalid subkey "["`)
			}

			// both field filters and list accesses start with '[', check the next character
			nextChar, n, _ := pathBytes.ReadRune()
			if nextChar == utf8.RuneError && n == 1 {
				return nil, fmt.Errorf("non UTF-8 character")
			}

			if nextChar == '.' {
				// we're parsing a field filter [.foo={foo}], let's parse the entire thing
				field, filter, err := parseFieldFilter(pathBytes)
				if err != nil {
					return nil, err
				}

				if rawFilters == nil {
					rawFilters = make(map[string]string)
				}

				if prevFilter, ok := rawFilters[field]; ok {
					return nil, fmt.Errorf("cannot apply more than one filter to the same field: [.%[1]s={%[2]s}] and [.%[1]s={%[3]s}]", field, prevFilter, filter)
				}
				rawFilters[field] = filter

				// the only things that can be between a field filter and a new sub-key
				// are other field filters
				expectFilterOrEnd = true
				continue
			}

			// we're parsing a new list accessor (e.g, [{n}]), save the previous
			// sub-key and continue. Only errors if last op was not successful read
			_ = pathBytes.UnreadRune()
			if err := finishSubkey(); err != nil {
				return nil, err
			}
			fallthrough

		default:
			if expectFilterOrEnd {
				return nil, fmt.Errorf("invalid sub-key: field filters, if present, must be at the end of a sub-key")
			}
			sb.WriteRune(char)
		}
	}

	// there should be a subkey to be finished (paths like "a." are invalid)
	if err := finishSubkey(); err != nil {
		return nil, err
	}

	return subkeys, nil
}

func parseFieldFilter(pathBytes *bytes.Buffer) (field, filter string, err error) {
	constraintSb := &strings.Builder{}
	var char rune
	for pathBytes.Len() > 0 {
		// ReadRune can only return EOF errors and we already checked Len() so the
		// error can be safely ignored here
		var n int
		char, n, _ = pathBytes.ReadRune()
		if char == utf8.RuneError && n == 1 {
			return "", "", fmt.Errorf("non UTF-8 character")
		}

		if char == ']' {
			// we're done reading the field filter, don't store the terminating ']'
			break
		}
		constraintSb.WriteRune(char)
	}

	if char != ']' {
		return "", "", fmt.Errorf("field filter terminated unexpectedly: must be in the format [.<field>={<param_name>}]")
	}

	constraintPair := constraintSb.String()
	parts := strings.Split(constraintPair, "=")
	if len(parts) != 2 ||
		!strings.HasPrefix(parts[1], "{") || !strings.HasSuffix(parts[1], "}") ||
		len(parts[1]) <= 2 {
		return "", "", fmt.Errorf("field filter must be in the format [.<field>={<param_name>}]")
	}
	s := strings.TrimPrefix(parts[1], "{")

	field, filter = parts[0], strings.TrimSuffix(s, "}")
	return field, filter, nil
}

// countAccessorsOfType returns the number of occurrences of path sub-keys of
// a given type of accessor (e.g., key placeholder, etc).
func countAccessorsOfType(accessors []Accessor, keyType AccessorType) (map[string]int, error) {
	var freqs map[string]int
	count := func(key Accessor) {
		if freqs == nil {
			freqs = make(map[string]int)
		}
		freqs[key.Name()]++
	}

	for _, acc := range accessors {
		if acc.Type() != keyType {
			continue
		}

		count(acc)
	}

	return freqs, nil
}

// View returns a view from the confdb schema.
func (s *Schema) View(view string) *View {
	return s.views[view]
}

// View carries access rules for a particular view in a confdb schema.
type View struct {
	Name   string
	rules  []viewRule
	schema *Schema
	params map[string]paramPresence
}

func (v *View) Schema() *Schema {
	return v.schema
}

// maxValueDepth is the limit on a value's nestedness. Creating a highly nested
// JSON value only requires a couple of bytes per level (e.g., {{...}}) but each
// of those would cause us allocate a frame on the stack.
var maxValueDepth = 64

// validateSetValue performs some basic checks on the value being set:
//   - map keys conform to the path sub-key regex
//   - containers must contain a scalar either directly or indirectly
//   - lists cannot contain null values, since they can only be used to unset
//     list elements which can change the meaning of subsequent writes.
//   - nestedness is limited.
func validateSetValue(initial any) error {
	for depth, values := 1, []any{initial}; len(values) > 0; depth++ {
		if depth > maxValueDepth {
			return fmt.Errorf("value cannot have more than %d nested levels", maxValueDepth)
		}

		upto := len(values)
		for i := 0; i < upto; i++ {
			switch typed := values[i].(type) {
			case []any:
				if len(typed) == 0 {
					return fmt.Errorf(`cannot set empty container: must contain at least one scalar`)
				}

				for _, el := range typed {
					if el == nil {
						return fmt.Errorf(`cannot set null value in list`)
					}
				}

				values = append(values, typed...)
			case map[string]any:
				if len(typed) == 0 {
					return fmt.Errorf(`cannot set empty container: must contain at least one scalar`)
				}

				for k, v := range typed {
					if !validSubkey.MatchString(k) {
						return fmt.Errorf(`key %q doesn't conform to required format: %s`, k, validSubkey.String())
					}

					values = append(values, v)
				}
			}
		}
		values = values[upto:]
	}

	return nil
}

// Set sets the named view to a specified non-nil value. Matches that cannot
// extract their data from the provided value will be considered as being unset.
// Optional constraints select the existing data to replace. List entries fill
// the selected positions in order, with extra entries appended.
func (v *View) Set(databag Databag, request string, value any, constraints map[string]any) error {
	if request == "" {
		return badRequestErrorFrom(v, "set", request, "")
	}

	opts := ParseOptions{AllowPlaceholders: false}
	accessors, err := ParsePathIntoAccessors(request, opts)
	if err != nil {
		return badRequestErrorFrom(v, "set", request, err.Error())
	}

	if err := validateSetValue(value); err != nil {
		return badRequestErrorFrom(v, "set", request, err.Error())
	}

	if value == nil {
		return fmt.Errorf("internal error: Set value cannot be nil")
	}

	matches, err := v.matchWriteRequest(accessors)
	if err != nil {
		return err
	}

	if len(matches) == 0 {
		return NewNoMatchError(v, "set", []string{request})
	}

	// sort less nested paths before more nested ones so that writes aren't overwritten
	getAccs := func(i int) []Accessor { return matches[i].storagePath }
	sort.Slice(matches, byAccessor(getAccs))

	var removals [][]Accessor
	var entryRemovals [][]Accessor
	var writes []pathValuePair
	suffixes := make([]string, 0, len(matches))
	for _, match := range matches {
		// expand the storage paths using the supplied value, so a write of
		// 	foo.{x} =  {"a": "b", "c": "d"} becomes two expanded matches:
		//		foo.a = b and foo.c = d
		suffixes = append(suffixes, JoinAccessors(match.unmatchedSuffix))
		pairs, err := getValuesThroughPaths(match.storagePath, match.unmatchedSuffix, value)
		if err != nil && !errors.Is(err, &NoDataError{}) {
			return badRequestErrorFrom(v, "set", request, err.Error())
		}

		// unconstrained case: just write values to paths or, if there's no value,
		// treat it as removing the value at the stored path.
		if len(constraints) == 0 {
			if len(pairs) == 0 {
				writes = append(writes, pathValuePair{path: match.storagePath})
			} else {
				writes = append(writes, pairs...)
			}
			continue
		}

		if len(pairs) == 0 {
			// there's no data for this match, but before unsetting the path we need
			// to consider constraints which might narrow the removal's scope
			pairs = []pathValuePair{{path: match.storagePath}}
		}

		// group path/value pairs that write to the same list (i.e., by selection path)
		groups := groupWritePairs(match.storagePath, pairs)
		for _, group := range groups {
			path := group.selectionPath
			adjusted, err := adjustListWrites(group.pairs, databag, path, constraints)
			if err != nil {
				if errors.Is(err, errNoMatchingEntry) {
					return fmt.Errorf("cannot write %q: %w", request, err)
				}
				return err
			}
			if path[len(path)-1].Type() == IndexPlaceholderType {
				entryRemovals = append(entryRemovals, adjusted.removals...)
			} else {
				removals = append(removals, adjusted.removals...)
			}

			adjusted.writes, err = injectWriteConstraints(path, adjusted.writes, constraints)
			if err != nil {
				return err
			}
			writes = append(writes, adjusted.writes...)
		}
	}

	sort.Strings(suffixes)
	// check if value is entirely used. If not, we fail so this is consistent
	// with doing the same write individually (one branch at a time)
	if err := checkForUnusedBranches(value, suffixes); err != nil {
		return badRequestErrorFrom(v, "set", request, err.Error())
	}

	operations := canonicalizeWrites(writes, removals, entryRemovals)
	for _, operation := range operations {
		if operation.value == nil {
			err = databag.Unset(operation.path)
		} else {
			err = databag.Set(operation.path, operation.value)
		}
		if err != nil {
			return err
		}
	}

	if err := databag.PruneEmpty(); err != nil {
		return err
	}

	data, err := databag.Data()
	if err != nil {
		return err
	}
	if err := v.schema.DatabagSchema.Validate(data); err != nil {
		return fmt.Errorf("cannot write data: %w", err)
	}
	return nil
}

// canonicalizeWrites orders field removals, writes, and entry removals such
// that removals don't impact subsequent writes by shifting list indexes. Field
// removals can go first because even if they leave an empty container, we only
// remove them at the end.
func canonicalizeWrites(writes []pathValuePair, fieldRemovals, entryRemovals [][]Accessor) []pathValuePair {
	// Remove duplicate and descendant paths, and order list removals from highest index down.
	pendingRemovals := canonicalizeRemovals(entryRemovals)

	newRemovals := make([][]Accessor, 0, len(pendingRemovals))
	for _, rmPath := range pendingRemovals {
		hasWrite := false
		var replacement any

		// check if something will write to this removed path, and if so, write an
		// empty container instead so we clear the fields but still leave the entry
		for _, write := range writes {
			if !pathsOverlap(rmPath, write.path) {
				continue
			}

			hasWrite = true
			if len(write.path) <= len(rmPath) {
				// An ancestor or exact write already replaces the entry, so discard its removal.
				replacement = nil
				break
			}

			// clear the fields but leave the entry
			replacement = emptyContainerForType(write.path[len(rmPath)])
		}

		if !hasWrite {
			// Keep entries without overlapping writes scheduled for removal after all writes.
			newRemovals = append(newRemovals, rmPath)
		} else if replacement != nil {
			// Clear old fields without shifting the list position needed by descendant writes.
			writes = append(writes, pathValuePair{path: rmPath, value: replacement})
		}
	}

	// Sort container replacements before descendant writes, preserving their original order for equal paths.
	sort.SliceStable(writes, byAccessor(func(i int) []Accessor { return writes[i].path }))

	// Remove fields first so replacement writes can restore explicitly supplied fields.
	fieldRemovals = canonicalizeRemovals(fieldRemovals)
	operations := make([]pathValuePair, 0, len(fieldRemovals)+len(writes)+len(newRemovals))
	for _, path := range fieldRemovals {
		operations = append(operations, pathValuePair{path: path})
	}
	operations = append(operations, writes...)

	// Remove unused entries last so earlier operations retain their original list indexes.
	for _, path := range newRemovals {
		operations = append(operations, pathValuePair{path: path})
	}
	return operations
}

// injectWriteConstraints injects missing constraint values in the path-value
// pairs. This is to avoid the user having to provide them once in the constraints
// and again in the write data. If the data already sets the constrained field,
// then it checks the two values are the same.
func injectWriteConstraints(path []Accessor, writes []pathValuePair, constraints map[string]any) ([]pathValuePair, error) {
	for _, write := range writes {
		for i, acc := range path {
			for field, parameter := range acc.FieldFilters() {
				constraint, ok := constraints[parameter]
				if !ok {
					continue
				}

				// If the value includes the constrained field, it must match the
				// constraint's value. If it's not present, we inject it
				if len(write.path) == i+1 {
					object, ok := write.value.(map[string]any)
					if !ok {
						continue
					}

					if existing, ok := object[field]; ok && !reflect.DeepEqual(existing, constraint) {
						return nil, fmt.Errorf("cannot write field %q: existing value conflicts with constraint %q", field, parameter)
					}

					object[field] = constraint
				} else {
					// if the write path implicitly assigns a value to the constrained
					// parameter, check that value matches the constraint
					if len(write.path) > i+1 &&
						write.path[i+1].Type() == MapKeyType &&
						write.path[i+1].Name() == field {

						// if the path goes beyond the constrained variable, then they
						// can't match since constraint values must be scalars
						if len(write.path) > i+2 || !reflect.DeepEqual(write.value, constraint) {
							return nil, fmt.Errorf("cannot write field %q: existing value conflicts with constraint %q", field, parameter)
						}

						// the supplied write already sets the constraint value
						continue
					}

					fieldPath := appendAccessor(write.path[:i+1], newKey(field, nil))
					writes = append(writes, pathValuePair{path: fieldPath, value: constraint})
				}
			}
		}
	}
	return writes, nil
}

type writeGroup struct {
	selectionPath []Accessor
	pairs         []pathValuePair
}

// groupWritePairs groups path-value pairs by the path prefix leading up to the
// first list. This is so the list index adjustments operate on all the writes
// to a particular list.
func groupWritePairs(storagePath []Accessor, pairs []pathValuePair) []writeGroup {
	var groups []writeGroup
	groupIndexes := make(map[string]int)

	for _, pair := range pairs {
		selectionPath := append([]Accessor(nil), storagePath...)
		for i, acc := range storagePath {
			if acc.Type() == IndexPlaceholderType {
				// a group contains all the writes to a particular list, once
				// adjustListWrites rewrites the indexes to this list it'll call this
				// again and group the paths according to the next list
				break
			}

			// create a selection path specific to this pair
			if acc.Type() == KeyPlaceholderType && pair.path[i].Type() == MapKeyType {
				selectionPath[i] = newKey(pair.path[i].Name(), acc.FieldFilters())
			}
		}

		key := JoinAccessors(selectionPath)
		index, ok := groupIndexes[key]
		if !ok {
			index = len(groups)
			groupIndexes[key] = index
			groups = append(groups, writeGroup{selectionPath: selectionPath})
		}

		groups[index].pairs = append(groups[index].pairs, pair)
	}

	return groups
}

type adjustedWrites struct {
	writes   []pathValuePair
	removals [][]Accessor
}

// requireMatchingEntry returns errNoMatchingEntry when a constrained write that
// has no index placeholder selects no existing object to replace. It resolves
// up to the last filter-bearing accessor, so a selected entry that still lacks
// the written field is a valid destination.
func requireMatchingEntry(bag Databag, path []Accessor, constraints map[string]any) error {
	last := -1
	for i, acc := range path {
		if len(acc.FieldFilters()) != 0 {
			last = i
		}
	}
	if last == -1 {
		return nil
	}

	matched, err := bag.ResolveRemoval(path[:last+1], constraints)
	if err != nil {
		return err
	}
	if len(matched) == 0 {
		return errNoMatchingEntry
	}
	return nil
}

// adjustListWrites takes path-value pairs and adjusts their indexes to write
// the correct place according to the selected stored data. For example,
// groups[0].items[0] can become groups[3].items[2]. Excess input entries are
// appended and, conversely, unused selections are considered as removals.
func adjustListWrites(pairs []pathValuePair, bag Databag, path []Accessor, constraints map[string]any) (adjustedWrites, error) {
	var result adjustedWrites
	hasValue := false
	for _, pair := range pairs {
		if pair.value != nil {
			hasValue = true
			break
		}
	}

	if !hasValue {
		// With no replacement value, collect the rule's matching destinations.
		selected, err := bag.ResolveRemoval(path, constraints)
		return adjustedWrites{removals: selected}, err
	}

	// we need to find the next index placeholder to adjust the indexes taken
	// by the write paths
	listAccIndex := -1
	for i, acc := range path {
		if acc.Type() == IndexPlaceholderType {
			listAccIndex = i
			break
		}
	}

	if listAccIndex == -1 {
		// a constrained write with no list indexes replaces an existing object,
		// so it must have a destination selected by the constraints
		if err := requireMatchingEntry(bag, path, constraints); err != nil {
			return adjustedWrites{}, err
		}

		result.writes = append(result.writes, pairs...)
		return result, nil
	}

	selected, err := bag.ResolveWrite(path, constraints)
	if err != nil {
		return adjustedWrites{}, err
	}
	sort.Slice(selected, byAccessor(func(i int) []Accessor { return selected[i] }))

	// group descendant paths of the same list index
	groups := make(map[int][]pathValuePair)
	var indexes []int
	for _, pair := range pairs {
		index, _ := strconv.Atoi(pair.path[listAccIndex].Name())
		if _, ok := groups[index]; !ok {
			indexes = append(indexes, index)
		}
		groups[index] = append(groups[index], pair)
	}
	sort.Ints(indexes)

	// find out the list length, where we'll put items to be appended
	nextAppend := 0
	parentPath := path[:listAccIndex]
	stored, err := bag.Get(parentPath, nil)
	if err != nil && !errors.Is(err, &NoDataError{}) {
		return adjustedWrites{}, err
	}
	if err == nil {
		list, ok := stored.([]any)
		if !ok {
			return adjustedWrites{}, fmt.Errorf("cannot write list entries at non-list path %q", JoinAccessors(parentPath))
		}
		nextAppend = len(list)
	}

	for i, inputIndex := range indexes {
		// these pairs have been adjusted up to the current position, we'll recurse
		// into this function to repeat the process for the next list
		var partialAdjusts []pathValuePair

		group := groups[inputIndex]

		var destination []Accessor
		if i < len(selected) {
			destination = selected[i]
		} else {
			// already filled all the selected indexes, need to start appending
			destination = appendAccessor(parentPath, newIndex(strconv.Itoa(nextAppend), nil))
			nextAppend++
		}

		for _, pair := range group {
			// use the resolved path up to the list (this will include the right index
			// to be replaced) plus the remaining of the pair's write path
			writePath := append(append([]Accessor(nil), destination...), pair.path[listAccIndex+1:]...)
			if pair.value == nil {
				// the element has no data for the rest of the rule, so unset the
				// scoped path at its destination
				unset, err := bag.ResolveRemoval(writePath, constraints)
				if err != nil {
					return adjustedWrites{}, err
				}
				result.removals = append(result.removals, unset...)
				continue
			}

			partialAdjusts = append(partialAdjusts, pathValuePair{path: writePath, value: pair.value})
		}

		if len(partialAdjusts) == 0 {
			continue
		}

		// we've rewritten the indexes for the current list but there may be other
		// nested lists. We need to group paths according to the next list and
		// repeat the process recursively until we have fully concrete paths
		nestedPath := append(append([]Accessor(nil), destination...), path[listAccIndex+1:]...)
		nestedGroups := groupWritePairs(nestedPath, partialAdjusts)
		for _, grp := range nestedGroups {
			child, err := adjustListWrites(grp.pairs, bag, grp.selectionPath, constraints)
			if err != nil {
				return adjustedWrites{}, err
			}

			result.writes = append(result.writes, child.writes...)
			result.removals = append(result.removals, child.removals...)
		}
	}

	// there are less input entries than the selected list, so remove the rest
	for i := len(indexes); i < len(selected); i++ {
		childPath := append(append([]Accessor(nil), selected[i]...), path[listAccIndex+1:]...)
		unused, err := bag.ResolveRemoval(childPath, constraints)
		if err != nil {
			return adjustedWrites{}, err
		}
		result.removals = append(result.removals, unused...)
	}
	return result, nil
}

type accGetter func(i int) []Accessor

func byAccessor(getAccs accGetter) func(x, y int) bool {
	return func(x, y int) bool {
		xPath := getAccs(x)
		yPath := getAccs(y)

		minLen := int(math.Min(float64(len(xPath)), float64(len(yPath))))
		for i := 0; i < minLen; i++ {
			xAcc := xPath[i]
			yAcc := yPath[i]
			if xAcc.Access() == yAcc.Access() {
				continue
			}

			// sort placeholders before literals so the latter override the former
			xPlaceholder := isPlaceholderAccessor(xAcc)
			yPlaceholder := isPlaceholderAccessor(yAcc)
			if xPlaceholder != yPlaceholder {
				return xPlaceholder
			}

			// index literals must be sorted numerically and not lexicographically
			if xAcc.Type() == ListIndexType && yAcc.Type() == ListIndexType {
				xNum, _ := strconv.Atoi(xAcc.Name())
				yNum, _ := strconv.Atoi(yAcc.Name())

				return xNum < yNum
			}

			return xAcc.Access() < yAcc.Access()
		}

		return len(xPath) < len(yPath)
	}
}

// Unset unsets the value at request in the named view. If constraints are
// provided, only the portion selected by them is removed.
func (v *View) Unset(databag Databag, request string, constraints map[string]any) error {
	if request == "" {
		return badRequestErrorFrom(v, "unset", request, "")
	}

	opts := ParseOptions{AllowPlaceholders: false}
	accessors, err := ParsePathIntoAccessors(request, opts)
	if err != nil {
		return badRequestErrorFrom(v, "unset", request, err.Error())
	}

	matches, err := v.matchWriteRequest(accessors)
	if err != nil {
		return err
	}

	if len(matches) == 0 {
		return NewNoMatchError(v, "unset", []string{request})
	}

	if err := v.checkUnconstrainedParams("unset", matches, constraints); err != nil {
		return err
	}

	var removalPaths [][]Accessor
	if len(constraints) == 0 {
		// nothing to filter out so the matched storage paths can be removed directly
		for _, match := range matches {
			removalPaths = append(removalPaths, match.storagePath)
		}
	} else {
		// Resolve every match before applying removals so earlier removals cannot
		// change the data against which later filters are evaluated.
		for _, match := range matches {
			matchedPaths, err := databag.ResolveRemoval(match.storagePath, constraints)
			if err != nil {
				return err
			}
			removalPaths = append(removalPaths, matchedPaths...)
		}

		// drop paths included in others and sort list items in reverse (to prevent
		// early removals from impacting others)
		removalPaths = canonicalizeRemovals(removalPaths)
	}

	for _, path := range removalPaths {
		if err := databag.Unset(path); err != nil {
			return err
		}
	}

	// Remove containers left empty by the databag unsets. This cannot be done in
	// the databag methods because list item removals can affect subsequent matches.
	// TODO: now that we resolve removals paths and sort list item removals in reverse,
	// we expand that to unconstrained removes and drop the pruning (for Unset() only)
	if err := databag.PruneEmpty(); err != nil {
		return err
	}

	data, err := databag.Data()
	if err != nil {
		return err
	}

	// TODO: when using a transaction, the data only changes on commit so this is
	// a bit of a waste. Maybe cache the result so we only do the first validation
	// and then in viewstate on Commit
	if err := v.schema.DatabagSchema.Validate(data); err != nil {
		return fmt.Errorf("cannot unset data: %w", err)
	}
	return nil
}

func (v *View) matchWriteRequest(request []Accessor) ([]requestMatch, error) {
	var matches []requestMatch
	for _, rule := range v.rules {
		placeholders, unmatchedSuffix, ok := rule.match(request)
		if !ok {
			continue
		}

		if !rule.isWriteable() {
			continue
		}

		matches = append(matches, requestMatch{
			storagePath:     rule.storagePath(placeholders),
			unmatchedSuffix: unmatchedSuffix,
			request:         rule.originalRequest,
		})
	}

	return matches, nil
}

// checkSchemaMismatch checks whether the rules accept compatible schema types.
// If not, then no data can satisfy these rules and the view should be rejected.
func checkSchemaMismatch(schema DatabagSchema, rules []viewRule) error {
	pathTypes := make(map[string][]SchemaType)
out:
	for _, rule := range rules {
		path := rule.originalStorage
		opts := ParseOptions{AllowPlaceholders: true}
		pathParts, err := ParsePathIntoAccessors(path, opts)
		if err != nil {
			return err
		}

		schemas, err := schema.SchemaAt(pathParts)
		if err != nil {
			var serr *schemaAtError
			if errors.As(err, &serr) {
				subParts := pathParts[:len(pathParts)-serr.left]
				subPath := JoinAccessors(subParts)

				return fmt.Errorf(`storage path %q for request %q is invalid after %q: %w`,
					path, rule.originalRequest, subPath, serr.err)
			}

			return fmt.Errorf(`internal error: unexpected error finding schema at %q: %w`, path, err)
		}

		var newTypes []SchemaType
		for _, schema := range schemas {
			switch t := schema.Type(); t {
			case Any:
				// schema accepts "any" so it's never incompatible w/ other paths
				continue out
			case Alt:
				// shouldn't happen except for programmer error because alternatives'
				// SchemaAt should return the composing schemas, not itself
				return fmt.Errorf(`internal error: unexpected Alt schema type along path`)
			default:
				newTypes = append(newTypes, t)
			}
		}

		for oldPath, oldTypes := range pathTypes {
			var pathMatch bool
		pathMatching:
			for _, newType := range newTypes {
				// find a pair of types in the two paths that can accept the same data
				for _, oldType := range oldTypes {
					if newType == oldType || (newType == Number && oldType == Int) || (newType == Int && oldType == Number) {
						// accept two different types of number since an int could apply to both
						pathMatch = true
						break pathMatching
					}
				}
			}

			if !pathMatch {
				oldSetStr, newSetStr := schemaTypesStr(oldTypes), schemaTypesStr(newTypes)
				return fmt.Errorf(`storage paths %q and %q for request %q require incompatible types: %s != %s`,
					oldPath, path, rule.originalRequest, oldSetStr, newSetStr)
			}
		}

		pathTypes[path] = newTypes
	}

	return nil
}

func schemaTypesStr(types []SchemaType) string {
	if len(types) == 1 {
		return types[0].String()
	}

	var sb strings.Builder
	sb.WriteRune('[')
	for i, typ := range types {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(typ.String())
	}
	sb.WriteRune(']')

	return sb.String()
}

// getValuesThroughPaths takes a match's storage path and unmatched request
// suffix and strips the outer layers of the value to be set so it can be used
// at the storage path. Parts of the suffix that are placeholders will be
// expanded based on what keys exist in the value at that point and the mapping
// will be used to complete the storage path.
var getValuesThroughPaths = getValuesThroughPathsImpl

// pathValuePair contains a storage path expanded using input keys and indexes,
// and the value to write there. List indexes may be adjusted before writing.
type pathValuePair struct {
	// path is a storage path with placeholders filled in both from the initial
	// matched request path and the value itself. For example, if we have a rule:
	// 'storage: foo.{bar}' and we set 'foo = {"a":"b"}', then the path here will
	// be "foo.a" the value will be "b").
	path  []Accessor
	value any
}

func getValuesThroughPathsImpl(storagePath []Accessor, unmatchedSuffix []Accessor, val any) ([]pathValuePair, error) {
	for unmatchedIndex, unmatchedPart := range unmatchedSuffix {
		switch unmatchedPart.Type() {
		case KeyPlaceholderType:
			mapVal, ok := val.(map[string]any)
			if !ok {
				return nil, fmt.Errorf(`expected map for unmatched request parts but got %T`, val)
			}

			var pathValuePairs []pathValuePair
			// suffix has an unmatched placeholder, try all possible values to fill it and
			// find the corresponding nested value.
			for cand, candVal := range mapVal {
				// we're using the possible paths to extract the relevant values from an
				// object to set so the field filters don't matter since these accessors
				// won't be used to traverse the databag
				newStoragePath := replaceAccessorWith(storagePath, unmatchedPart.Name(), KeyPlaceholderType, newKey(cand, nil))
				nestedPathValuePairs, err := getValuesThroughPathsImpl(newStoragePath, unmatchedSuffix[unmatchedIndex+1:], candVal)
				if err != nil {
					if errors.Is(err, &NoDataError{}) {
						// this key has no data for the remaining suffix so the value at
						// the corresponding path is removed
						pathValuePairs = append(pathValuePairs, pathValuePair{path: newStoragePath})
						continue
					}
					return nil, err
				}

				pathValuePairs = append(pathValuePairs, nestedPathValuePairs...)
			}

			if len(pathValuePairs) == 0 {
				// the value has no keys to fill the placeholder with
				return nil, &NoDataError{}
			}
			return pathValuePairs, nil

		case MapKeyType:
			// use the non-placeholder parts of the suffix to find the value to write
			mapVal, ok := val.(map[string]any)
			if !ok {
				return nil, fmt.Errorf(`expected map for unmatched request parts but got %T`, val)
			}

			val, ok = mapVal[unmatchedPart.Name()]
			if !ok {
				// matched a write path that doesn't have corresponding data in the value
				// so signal that scenario, such that Set() can interpret it as unsetting the path
				return nil, &NoDataError{}
			}

		case IndexPlaceholderType:
			list, ok := val.([]any)
			if !ok {
				return nil, fmt.Errorf(`expected list for unmatched request parts but got %T`, val)
			}

			// TODO: can this be optimised? Maybe by changing the databag logic to be more
			// match-aware instead of using these values to expand the matches?
			var pathValuePairs []pathValuePair
			for i, el := range list {
				// constraints don't matter here (see comment under KeyPlaceholderType case)
				cand := newIndex(strconv.Itoa(i), nil)
				newStoragePath := replaceAccessorWith(storagePath, unmatchedPart.Name(), IndexPlaceholderType, cand)
				nestedPathValuePairs, err := getValuesThroughPathsImpl(newStoragePath, unmatchedSuffix[unmatchedIndex+1:], el)
				if err != nil {
					if errors.Is(err, &NoDataError{}) {
						// this element has no data for the remaining suffix so the value
						// at the corresponding path is removed
						pathValuePairs = append(pathValuePairs, pathValuePair{path: newStoragePath})
						continue
					}
					return nil, err
				}

				pathValuePairs = append(pathValuePairs, nestedPathValuePairs...)
			}

			// we ensure lists aren't empty, so this is guaranteed to have something
			return pathValuePairs, nil

		case ListIndexType:
			// we don't allow literal indexes in request paths and check this early
			// so shouldn't be possible to hit this
			return nil, fmt.Errorf("internal error: unexpected index %q in unmatched suffix", unmatchedPart)
		}
	}

	// we reached the end of the suffix (there are no unmatched placeholders) so
	// we have the full storage path and final value
	return []pathValuePair{{path: storagePath, value: val}}, nil
}

func replaceAccessorWith(path []Accessor, keyName string, accType AccessorType, newValue Accessor) []Accessor {
	replacedPath := make([]Accessor, len(path))
	copy(replacedPath, path)

	for i, part := range replacedPath {
		if part.Type() == accType && part.Name() == keyName {
			replacedPath[i] = newValue
		}
	}

	return replacedPath
}

// checkForUnusedBranches checks that the value is entirely covered by the paths.
func checkForUnusedBranches(value any, paths []string) error {
	// prune each path from the value. If anything is left at the end, the paths
	// don't collectively cover the entire value and we should error so the user
	// isn't later surprised that some of they set isn't there

	copyValue := deepCopy(value)
	for i, path := range paths {
		if i > 0 && path == paths[i-1] {
			// we don't strictly need to do this since a repeated path would just
			// no-op, but this is cheap and saves time
			continue
		}

		var err error
		var pathParts []Accessor

		if path != "" {
			opts := ParseOptions{AllowPlaceholders: true, AllowPathSuffix: true}
			pathParts, err = ParsePathIntoAccessors(path, opts)
			if err != nil {
				return err
			}
		}

		copyValue, err = prunePathInValue(pathParts, copyValue)
		if err != nil {
			return err
		}
	}

	// after pruning each path the value is nil, so all of it is used
	if copyValue == nil {
		return nil
	}

	return fmt.Errorf("value contains unused data: %v", copyValue)
}

// deepCopy returns a deep copy of the value. Only supports the types that the
// API can take (so maps, slices and primitive types).
func deepCopy(value any) any {
	switch typeVal := value.(type) {
	case map[string]any:
		mapCopy := make(map[string]any, len(typeVal))
		for k, v := range typeVal {
			mapCopy[k] = deepCopy(v)
		}
		return mapCopy

	case []any:
		sliceCopy := make([]any, 0, len(typeVal))
		for _, v := range typeVal {
			sliceCopy = append(sliceCopy, deepCopy(v))
		}
		return sliceCopy

	default:
		return value
	}
}

func prunePathInValue(parts []Accessor, val any) (any, error) {
	if len(parts) == 0 {
		return nil, nil
	} else if val == nil {
		return nil, nil
	}

	switch parts[0].Type() {
	case KeyPlaceholderType:
		mapVal, ok := val.(map[string]any)
		if !ok {
			// shouldn't happen since we already checked this
			return nil, fmt.Errorf(`internal error: expected map but got %T`, val)
		}

		nested := make(map[string]any)
		for k, v := range mapVal {
			newVal, err := prunePathInValue(parts[1:], v)
			if err != nil {
				return nil, err
			}

			if newVal != nil {
				nested[k] = newVal
			}
		}

		if len(nested) == 0 {
			return nil, nil
		}

		return nested, nil

	case IndexPlaceholderType:
		list, ok := val.([]any)
		if !ok {
			// shouldn't happen since we already checked this
			return nil, fmt.Errorf(`internal error: expected list but got %T`, val)
		}

		nested := make([]any, 0, len(list))
		for _, v := range list {
			newVal, err := prunePathInValue(parts[1:], v)
			if err != nil {
				return nil, err
			}

			if newVal != nil {
				nested = append(nested, newVal)
			}
		}

		if len(nested) == 0 {
			return nil, nil
		}

		return nested, nil

	case MapKeyType:
		mapVal, ok := val.(map[string]any)
		if !ok {
			// shouldn't happen since we already checked this
			return nil, fmt.Errorf(`internal error: expected map but got %T`, val)
		}

		nested, ok := mapVal[parts[0].Name()]
		if !ok {
			// may happen if another path already covered this branch
			return mapVal, nil
		}

		newValue, err := prunePathInValue(parts[1:], nested)
		if err != nil {
			return nil, err
		}

		if newValue == nil {
			delete(mapVal, parts[0].Name())
		} else {
			mapVal[parts[0].Name()] = newValue
		}

		if len(mapVal) == 0 {
			return nil, nil
		}
		return mapVal, nil

	case ListIndexType:
		// we don't allow literal indexes in request paths and check this early
		// so shouldn't be possible to hit this
		return nil, fmt.Errorf("internal error: unexpected index %q in request path", parts[0])

	default:
		return nil, fmt.Errorf("internal error: unknown key type %d", parts[0].Type())
	}
}

// namespaceResult creates a nested namespace around the result that corresponds
// to the unmatched entry parts. Unmatched placeholders are filled in using maps
// of all the matching values in the databag.
func namespaceResult(res any, unmatchedSuffix []Accessor) (any, error) {
	if len(unmatchedSuffix) == 0 {
		return res, nil
	}

	// we use nil to indicate missing results in a list (if we just did not
	// include them, the subsequent values would be out of order). Skip it
	if res == nil {
		return nil, nil
	}

	// check if the part is an unmatched placeholder which should have been filled
	// by the databag with all possible values
	switch part := unmatchedSuffix[0]; part.Type() {
	case KeyPlaceholderType:
		values, ok := res.(map[string]any)
		if !ok {
			return nil, errors.New("internal error: expected storage to return map for unmatched key placeholder")
		}

		level := make(map[string]any, len(values))
		for k, v := range values {
			nested, err := namespaceResult(v, unmatchedSuffix[1:])
			if err != nil {
				return nil, err
			}

			level[k] = nested
		}

		return level, nil

	case IndexPlaceholderType:
		values, ok := res.([]any)
		if !ok {
			return nil, errors.New("internal error: expected storage to return list for unmatched index placeholder")
		}

		list := make([]any, 0, len(values))
		for _, v := range values {
			nested, err := namespaceResult(v, unmatchedSuffix[1:])
			if err != nil {
				return nil, err
			}

			list = append(list, nested)
		}

		return list, nil

	case MapKeyType:
		nested, err := namespaceResult(res, unmatchedSuffix[1:])
		if err != nil {
			return nil, err
		}

		return map[string]any{part.Name(): nested}, nil

	case ListIndexType:
		// we don't allow literal indexes in request paths and check this early
		// so shouldn't be possible to hit this
		return nil, fmt.Errorf("internal error: unexpected index %q in unmatched suffix", part)

	default:
		return nil, fmt.Errorf("internal error: unknown key type %d", part.Type())
	}
}

type UnconstrainedParamsError struct {
	operation     string
	unconstrained map[string][]string
}

func (e *UnconstrainedParamsError) Error() string {
	var sb strings.Builder
	reqs := keys(e.unconstrained)
	sort.Strings(reqs)

	for i, req := range reqs {
		params := e.unconstrained[req]
		if i > 0 {
			sb.WriteRune('\n')
		}

		paramStr := i18n.G("parameter ")
		if len(params) > 1 {
			paramStr = i18n.G("parameters ")
		}
		paramStr += strutil.Quoted(params)

		sb.WriteString(fmt.Sprintf(i18n.G("cannot %s %q: filter %s must be constrained"), e.operation, req, paramStr))
	}

	return sb.String()
}

func (e *UnconstrainedParamsError) Is(err error) bool {
	_, ok := err.(*UnconstrainedParamsError)
	return ok
}

func newUnconstrainedParamsError(op string, unconstrained map[string][]string) error {
	return &UnconstrainedParamsError{
		operation:     op,
		unconstrained: unconstrained,
	}
}

func (v *View) checkUnconstrainedParams(op string, matches []requestMatch, constraints map[string]any) error {
	if op != "get" && op != "set" && op != "unset" {
		return fmt.Errorf(`internal error: operation expected to be "get", "set" or "unset"`)
	}

	unconstrainedReqs := make(map[string][]string)
	for _, m := range matches {
		for _, acc := range m.storagePath {
			if acc.FieldFilters() == nil {
				continue
			}

			for _, param := range acc.FieldFilters() {
				pres, ok := v.params[param]
				if !ok {
					// we checked this at schema creation so this shouldn't happen
					return fmt.Errorf(`internal error: filter parameter %q must be declared in "parameters" stanza`, param)
				}

				if _, ok := constraints[param]; ok {
					// operation constrains this param, nothing to check
					continue
				}

				switch {
				case pres == required:
					fallthrough
				case pres == requiredOnRead && op == "get":
					fallthrough
				case pres == requiredOnWrite && (op == "set" || op == "unset"):
					params := unconstrainedReqs[m.request]
					params = append(params, param)
					unconstrainedReqs[m.request] = params
				}
			}
		}
	}

	if len(unconstrainedReqs) != 0 {
		return newUnconstrainedParamsError(op, unconstrainedReqs)
	}
	return nil
}

// CheckAllConstraintsAreUsed returns a UnmatchedConstraintsError if any
// constraints are unused across all the matching rules' storage paths (after
// replacing matched placeholders from request paths), otherwise returns nil.
func (v *View) CheckAllConstraintsAreUsed(op string, requests []string, constraints map[string]any) error {
	// TODO: when we start using this for constrained writes, we need to take in
	// the value as well and use it "fill in" the paths, as we do in Set().
	if len(constraints) == 0 {
		return nil
	}

	if len(requests) == 0 {
		requests = []string{""}
	}

	constraintPlaceholders := make(map[string]struct{}, len(constraints))
	for k := range constraints {
		constraintPlaceholders[k] = struct{}{}
	}

	opts := ParseOptions{AllowPlaceholders: false}
	for _, request := range requests {
		accessors, err := ParsePathIntoAccessors(request, opts)
		if err != nil {
			return badRequestErrorFrom(v, op, request, err.Error())
		}

		var matches []requestMatch
		if op == "get" {
			matches, err = v.matchGetRequest(accessors)
		} else {
			matches, err = v.matchWriteRequest(accessors)
			if err == nil && len(matches) == 0 {
				err = NewNoMatchError(v, op, []string{request})
			}
		}
		if err != nil {
			return err
		}

		for _, match := range matches {
			// check against storage path as field filters are specified
			// only in storage path
			for _, acc := range match.storagePath {
				if acc.Type() == KeyPlaceholderType {
					delete(constraintPlaceholders, acc.Name())
					if len(constraintPlaceholders) == 0 {
						return nil
					}
				}
				for _, param := range acc.FieldFilters() {
					delete(constraintPlaceholders, param)
					if len(constraintPlaceholders) == 0 {
						return nil
					}
				}
			}
		}
	}

	unusedConstraints := keys(constraintPlaceholders)
	sort.Strings(unusedConstraints)
	return newUnmatchedConstraintsError(v, op, requests, unusedConstraints)
}

// ValidateConstraints checks that every constraint value is a non-null scalar.
func ValidateConstraints(constraints map[string]any) error {
	// TODO: reject anything other than a string (for now) and move the call site
	// to confdbstate (so it covers API, snapctl & devicemgmt)
	for k, v := range constraints {
		var typeStr string
		switch v.(type) {
		case nil:
			typeStr = "null"
		case []any:
			typeStr = "array"
		case map[string]any:
			typeStr = "map"
		default:
			continue
		}

		return fmt.Errorf("constraint value must be non-null scalar but parameter %q has %s constraint", k, typeStr)
	}

	return nil
}

func getVisibilitiesToPrune(userAccess Access) []Visibility {
	if userAccess == AdminAccess {
		return nil
	}
	return []Visibility{SecretVisibility}
}

type Access int

const (
	AdminAccess Access = iota
	UnprivilegedAccess
)

// Get returns the view value identified by the request after the constraints
// have been applied to any matching filter in the storage path. The userAccess
// determines whether data with restrictive visibility levels are returned.
// If the request cannot be matched against any rule, it returns a NoMatchError,
// and if no data is stored for the request, a NoDataError is returned. If data
// would have been returned but was removed due to the visibility level, then a
// UnauthorizedAccessError is returned.
func (v *View) Get(databag Databag, request string, constraints map[string]any, userAccess Access) (any, error) {
	var accessors []Accessor
	if request != "" {
		var err error
		opts := ParseOptions{AllowPlaceholders: false}
		accessors, err = ParsePathIntoAccessors(request, opts)
		if err != nil {
			return nil, badRequestErrorFrom(v, "get", request, err.Error())
		}
	}

	matches, err := v.matchGetRequest(accessors)
	if err != nil {
		return nil, err
	}

	if err := v.checkUnconstrainedParams("get", matches, constraints); err != nil {
		return nil, err
	}

	visibilities := getVisibilitiesToPrune(userAccess)
	allUnauthorized := len(visibilities) > 0
	var merged any
	for _, match := range matches {
		bag := databag
		if len(visibilities) > 0 {
			data, err := databag.Data()
			if err != nil {
				return nil, err
			}
			data, err = v.schema.DatabagSchema.PruneByVisibility(match.storagePath, visibilities, data)
			if err != nil {
				if errors.Is(err, &UnauthorizedAccessError{}) || errors.Is(err, &NoDataError{}) {
					continue
				}
				return nil, err
			}
			allUnauthorized = false
			var decoded map[string]json.RawMessage
			if err := jsonutil.DecodeWithNumber(bytes.NewReader(data), &decoded); err != nil {
				_, ok := err.(*json.UnmarshalTypeError)
				if !ok {
					return nil, err
				}
			}
			bag = JSONDatabag(decoded)
		}

		val, err := bag.Get(match.storagePath, constraints)
		if err != nil {
			if errors.Is(err, &NoDataError{}) {
				continue
			}
			return nil, err
		}

		// build a namespace around the result based on the unmatched suffix parts
		val, err = namespaceResult(val, match.unmatchedSuffix)
		if err != nil {
			return nil, err
		}

		// merge result with results from other matching rules
		merged, err = mergeNamespaces(merged, val)
		if err != nil {
			return nil, err
		}
	}

	if merged == nil {
		var requests []string
		if request != "" {
			requests = []string{request}
		}
		if allUnauthorized {
			return nil, &UnauthorizedAccessError{request: request, operation: "get", viewID: v.ID()}
		}
		return nil, NewNoDataError(v, requests)
	}

	return merged, nil
}

// mergeNamespaces takes two results of reading confdb (the same request can match
// many view paths) and merges them recursively. The results should be possible to
// merge as long as the types are consistent. This isn't guaranteed to be true,
// if the schema rules allow for strange mappings.
func mergeNamespaces(old, new any) (any, error) {
	if old == nil {
		return new, nil
	} else if new == nil {
		return old, nil
	}

	oldType, newType := reflect.TypeOf(old).Kind(), reflect.TypeOf(new).Kind()
	if oldType != newType {
		return nil, fmt.Errorf("cannot merge results of different types %T, %T", old, new)
	}

	if oldType != reflect.Map && oldType != reflect.Slice {
		// if the values are both scalars, the new value replaces the old one
		return new, nil
	}

	if oldType == reflect.Map {
		oldMap, newMap := old.(map[string]any), new.(map[string]any)
		return mergeMaps(oldMap, newMap)
	}

	oldList, newList := old.([]any), new.([]any)
	return mergeLists(oldList, newList)
}

// mergeMaps merges two maps recursively, combining the merged values into a
// single map.
func mergeMaps(old, new map[string]any) (map[string]any, error) {
	for k, v := range new {
		if storeVal, ok := old[k]; ok {
			merged, err := mergeNamespaces(storeVal, v)
			if err != nil {
				return nil, err
			}
			v = merged
		}

		old[k] = v
	}

	return old, nil
}

// mergeLists merges two lists of results recursively. The lists are merged
// by merging the element from both until one list runs out of elements to merge,
// at that point the other list's remaining are appended.
func mergeLists(old, new []any) ([]any, error) {
	for i, oldEl := range old {
		if i >= len(new) {
			break
		}

		merged, err := mergeNamespaces(oldEl, new[i])
		if err != nil {
			return nil, err
		}
		old[i] = merged
	}

	if len(old) < len(new) {
		old = append(old, new[len(old):]...)
	}
	return old, nil
}

// ReadAffectsEphemeral returns true if any of the requests might be used to
// set ephemeral data. The requests are mapped to storage paths as in GetViaView.
func (v *View) ReadAffectsEphemeral(requests []string, constraints map[string]any) (bool, error) {
	if len(requests) == 0 {
		// try to match all like we'd to read
		requests = []string{""}
	}

	opts := ParseOptions{AllowPlaceholders: false}
	var paths [][]Accessor
	for _, request := range requests {
		accessors, err := ParsePathIntoAccessors(request, opts)
		if err != nil {
			return false, err
		}

		matches, err := v.matchGetRequest(accessors)
		if err != nil {
			if errors.Is(err, &NoMatchError{}) {
				// we serve partial reads so check other paths
				continue
			}
			// no match
			return false, err
		}

		for _, match := range matches {
			// use constraints to fill in placeholders so ephemeral check cuts out
			// unnecessary branches
			if len(constraints) != 0 {
				for i, acc := range match.storagePath {
					if acc.Type() != KeyPlaceholderType {
						continue
					}

					val, ok := constraints[acc.Name()]
					if !ok {
						continue
					}

					valStr, ok := val.(string)
					if !ok {
						continue
					}

					match.storagePath[i] = newKey(valStr, acc.FieldFilters())
				}
			}

			paths = append(paths, match.storagePath)
		}
	}

	if len(paths) == 0 {
		return false, NewNoMatchError(v, "get", requests)
	}

	schema := []DatabagSchema{v.schema.DatabagSchema}
	for _, path := range paths {
		ephemeral, err := anyEphemeralSchema(schema, path)
		if err != nil {
			// shouldn't be possible unless there's a view/schema mismatch
			return false, fmt.Errorf("cannot check if read affects ephemeral data: %v", err)
		}

		if ephemeral {
			return true, nil
		}
	}

	return false, nil
}

// WriteAffectsEphemeral returns true if the storage paths can affect ephemeral
// data.
func (v *View) WriteAffectsEphemeral(paths [][]Accessor) (bool, error) {
	schema := []DatabagSchema{v.schema.DatabagSchema}
	for _, path := range paths {
		ephemeral, err := anyEphemeralSchema(schema, path)
		if err != nil {
			// shouldn't be possible unless the paths don't match the schema somehow
			return false, fmt.Errorf("cannot check if write affects ephemeral data: %v", err)
		}

		if ephemeral {
			return true, nil
		}
	}

	return false, nil
}

func anyEphemeralSchema(schemas []DatabagSchema, pathParts []Accessor) (bool, error) {
	for _, schema := range schemas {
		if schema.Ephemeral() {
			return true, nil
		}

		if len(pathParts) == 0 {
			if schema.NestedEphemeral() {
				return true, nil
			}
			continue
		}

		nestedSchemas, err := schema.SchemaAt([]Accessor{pathParts[0]})
		if err != nil {
			return false, err
		}

		eph, err := anyEphemeralSchema(nestedSchemas, pathParts[1:])
		if err != nil {
			return false, err
		}

		if eph {
			return true, nil
		}
	}

	return false, nil
}

type requestMatch struct {
	// storagePath contains the storage path specified in the matching entry with
	// any placeholders provided by the request filled in.
	storagePath []Accessor

	// unmatchedSuffix contains the nested suffix of the entry's request that
	// wasn't matched by the request.
	unmatchedSuffix []Accessor

	// request is the full request as it appears in the assertion's access rule.
	request string
}

// matchGetRequest either returns the first exact match for the request or, if
// no entry is an exact match, one or more entries that the request matches a
// prefix of. If no match is found, a NoMatchError is returned.
func (v *View) matchGetRequest(accessors []Accessor) (matches []requestMatch, err error) {
	requestToAccs := make(map[string][]Accessor)
	for _, rule := range v.rules {
		placeholders, unmatchedSuffix, ok := rule.match(accessors)
		if !ok {
			continue
		}

		if !rule.isReadable() {
			continue
		}
		m := requestMatch{
			storagePath:     rule.storagePath(placeholders),
			unmatchedSuffix: unmatchedSuffix,
			request:         rule.originalRequest,
		}
		matches = append(matches, m)

		reqAccs := make([]Accessor, len(rule.request))
		for i, acc := range rule.request {
			reqAccs[i] = acc.(Accessor)
		}
		requestToAccs[rule.originalRequest] = reqAccs
	}

	if len(matches) == 0 {
		request := JoinAccessors(accessors)
		return nil, NewNoMatchError(v, "get", []string{request})
	}

	// sort matches by request to ensure that more specific and nested matches are read after
	getAccs := func(i int) []Accessor { return requestToAccs[matches[i].request] }
	sort.Slice(matches, byAccessor(getAccs))

	return matches, nil
}

func (v *View) ID() string { return v.schema.Account + "/" + v.schema.Name + "/" + v.Name }

func dotPrecedesAccessorType(acc Accessor) bool {
	return acc.Type() != IndexPlaceholderType && acc.Type() != ListIndexType
}

func JoinAccessors(parts []Accessor) string {
	var sb strings.Builder
	for i, part := range parts {
		if dotPrecedesAccessorType(part) && i != 0 {
			sb.WriteRune('.')
		}
		sb.WriteString(part.Access())

		filters := part.FieldFilters()
		fields := keys(filters)
		sort.Strings(fields)
		for _, field := range fields {
			fmt.Fprintf(&sb, "[.%s={%s}]", field, filters[field])
		}
	}

	return sb.String()
}

// viewRule represents an individual view rule. It can be used to match a
// request and map it into a corresponding storage path, potentially with
// placeholders filled in.
type viewRule struct {
	originalRequest string
	originalStorage string

	request []requestMatcher
	storage []Accessor
	access  accessType
}

// match returns true if the accessors match the pattern exactly or as a prefix.
// If placeholders are "filled in" when matching, those are returned in "matched"
// according to which kind of placeholder they are. If the accessors match as a
// prefix, the remaining suffix is returned.
func (p viewRule) match(reqAccessors []Accessor) (matched *matchedPlaceholders, unmatched []Accessor, match bool) {
	if len(p.request) < len(reqAccessors) {
		return nil, nil, false
	}

	matched = &matchedPlaceholders{}
	for i, acc := range reqAccessors {
		if !p.request[i].match(acc, matched) {
			return nil, nil, false
		}
	}

	// we match requests on a prefix of rule paths, save the unmatched suffix
	for _, key := range p.request[len(reqAccessors):] {
		unmatched = append(unmatched, key)
	}

	return matched, unmatched, true
}

// storagePath takes a matchedPlaceholders struct mapping key and index
// placeholder names to their values in the view name and returns the path with
// its placeholder values filled in with the map's values.
func (p viewRule) storagePath(matched *matchedPlaceholders) []Accessor {
	var accessors []Accessor
	for _, acc := range p.storage {
		switch acc.Type() {
		case KeyPlaceholderType:
			if match, ok := matched.key[acc.Name()]; ok {
				acc = newKey(match, acc.FieldFilters())
			}

		case IndexPlaceholderType:
			if match, ok := matched.index[acc.Name()]; ok {
				acc = newIndex(match, acc.FieldFilters())
			}
		}
		accessors = append(accessors, acc)
	}

	return accessors
}

func (p viewRule) isReadable() bool {
	return p.access == readWrite || p.access == read
}

func (p viewRule) isWriteable() bool {
	return p.access == readWrite || p.access == write
}

// pattern is an individual subkey of a dot-separated name or path pattern. It
// can be a literal value of a placeholder delineated by curly brackets.
type requestMatcher interface {
	Accessor

	match(acc Accessor, matched *matchedPlaceholders) bool
}

// placeholder represents a subkey of a name/path (e.g., "{foo}") that can match
// with any value and map it from the input name to the path.
type keyPlaceholder struct {
	value        string
	fieldFilters map[string]string
}

func newKeyPlaceholder(value string, fieldFilters map[string]string) keyPlaceholder {
	return keyPlaceholder{
		value:        value,
		fieldFilters: fieldFilters,
	}
}

// match adds an entry to matchedPlaceholders mapping this placeholder key to the
// supplied accessor's string value and returns true (a placeholder matches
// with any value).
func (p keyPlaceholder) match(acc Accessor, matched *matchedPlaceholders) bool {
	if acc.Type() != MapKeyType {
		return false
	}

	matched.setKey(p.Name(), acc.Name())
	return true
}

func (p keyPlaceholder) Access() string {
	return "{" + p.Name() + "}"
}

func (p keyPlaceholder) Name() string                    { return p.value }
func (p keyPlaceholder) Type() AccessorType              { return KeyPlaceholderType }
func (p keyPlaceholder) FieldFilters() map[string]string { return p.fieldFilters }

type matchedPlaceholders struct {
	index map[string]string
	key   map[string]string
}

func (m *matchedPlaceholders) setKey(placeholderName, keyValue string) {
	if m.key == nil {
		m.key = make(map[string]string)
	}
	m.key[placeholderName] = keyValue
}

func (m *matchedPlaceholders) setIndex(placeholderName, indexValue string) {
	if m.index == nil {
		m.index = make(map[string]string)
	}
	m.index[placeholderName] = indexValue
}

// indexPlaceholder represents a subkey of a name/path (e.g., "[{n}]") that can
// match an index value and map it from the input name to the path.
type indexPlaceholder struct {
	value        string
	fieldFilters map[string]string
}

func newIndexPlaceholder(value string, fieldFilters map[string]string) indexPlaceholder {
	return indexPlaceholder{
		value:        value,
		fieldFilters: fieldFilters,
	}
}

// match checks if the accessor can be used to index a list. If so, it adds an
// entry to matchedPlaceholders mapping this placeholder key to the supplied
// accessor's string value and returns true.
func (p indexPlaceholder) match(acc Accessor, matched *matchedPlaceholders) bool {
	if acc.Type() != ListIndexType {
		return false
	}

	matched.setIndex(p.Name(), acc.Name())
	return true
}

func (p indexPlaceholder) Access() string                  { return "[{" + p.Name() + "}]" }
func (p indexPlaceholder) Name() string                    { return p.value }
func (p indexPlaceholder) Type() AccessorType              { return IndexPlaceholderType }
func (p indexPlaceholder) FieldFilters() map[string]string { return p.fieldFilters }

// key is a non-placeholder object key.
type key struct {
	value        string
	fieldFilters map[string]string
}

func newKey(value string, fieldFilters map[string]string) key {
	return key{
		value:        value,
		fieldFilters: fieldFilters,
	}
}

// match returns true if the subkey is equal to the literal key.
func (k key) match(acc Accessor, _ *matchedPlaceholders) bool {
	return acc.Type() == MapKeyType && k.Name() == acc.Name()
}

func (k key) Access() string                  { return k.Name() }
func (k key) Name() string                    { return k.value }
func (k key) Type() AccessorType              { return MapKeyType }
func (p key) FieldFilters() map[string]string { return p.fieldFilters }

type index struct {
	value        string
	fieldFilters map[string]string
}

func newIndex(value string, fieldFilters map[string]string) index {
	return index{
		value:        value,
		fieldFilters: fieldFilters,
	}
}

func (i index) Access() string                  { return "[" + i.Name() + "]" }
func (i index) Name() string                    { return i.value }
func (i index) Type() AccessorType              { return ListIndexType }
func (i index) FieldFilters() map[string]string { return i.fieldFilters }

// JSONDatabag is a simple Databag implementation that keeps JSON in-memory.
type JSONDatabag map[string]json.RawMessage

// NewJSONDatabag returns a Databag implementation that stores data in JSON.
// The top-level of the JSON structure is always a map.
func NewJSONDatabag() JSONDatabag {
	return JSONDatabag(make(map[string]json.RawMessage))
}

// Get takes a path parsed into accessors and a pointer to a variable into
// which the result should be written.
func (s JSONDatabag) Get(accessors []Accessor, constraints map[string]any) (any, error) {
	// TODO: create this in the return below as well?
	var value any
	if err := get(accessors, 0, s, constraints, &value); err != nil {
		return nil, err
	}

	return value, nil
}

// get takes a list of accessors, parsed from a path, and uses it to traverse a
// JSON object. The accessors can be literals, in which case that value is used to
// traverse the tree, or placeholders (e.g., "{foo}"). For placeholders,
// we take all sub-paths and try to match the remaining path. The results for
// any sub-path that matched the request path are then merged in a map and returned.
func get(accessors []Accessor, index int, node any, constraints map[string]any, result *any) error {
	// the first level will be typed as JSONDatabag so we have to convert it
	if bag, ok := node.(JSONDatabag); ok {
		node = map[string]json.RawMessage(bag)
	}

	switch node := node.(type) {
	case map[string]json.RawMessage:
		return getMap(accessors, index, node, constraints, result)
	case []json.RawMessage:
		return getList(accessors, index, node, constraints, result)
	default:
		// should be impossible since we handle terminal cases in the type specific functions
		path := JoinAccessors(accessors[:index+1])
		return fmt.Errorf("internal error: expected level %q to be map or list but got %T", path, node)
	}
}

// getMap traverses node (a decoded JSON object) and, depending on the path being
// followed, does one of the following:
//   - decodes a value from it into the result parameter
//   - decodes all map entries, if the path ends in an unmatched placeholder
//   - goes into one specific sub-path and recurses into get()
//   - goes into potentially many sub-paths and merges the results, if the current
//     path sub-key is an unmatched placeholder
func getMap(accessors []Accessor, index int, node map[string]json.RawMessage, constraints map[string]any, result *any) error {
	acc := accessors[index]

	var matchAll bool
	var rawLevel json.RawMessage
	if acc.Type() == MapKeyType {
		var ok bool
		rawLevel, ok = node[acc.Name()]
		if !ok {
			return &NoDataError{}
		}

		entry := entry{key: acc.Name(), value: rawLevel}
		if ok, err := matchesReadConstraints(acc, entry, constraints); err != nil {
			return err
		} else if !ok {
			return &NoDataError{}
		}
	} else if acc.Type() == KeyPlaceholderType {
		matchAll = true
	} else {
		pathPrefix := JoinAccessors(accessors[:index])
		return fmt.Errorf("cannot use %q to access map at path %q", acc.Access(), pathPrefix)
	}

	// read the final value
	if index == len(accessors)-1 {
		if matchAll {
			// request ends in placeholder so return map to all values (but unmarshal the rest first)
			level := make(map[string]any, len(node))
			for k, v := range node {
				entry := entry{key: k, value: v}
				if ok, err := matchesReadConstraints(acc, entry, constraints); err != nil {
					return err
				} else if !ok {
					continue
				}

				var deser any
				if err := json.Unmarshal(v, &deser); err != nil {
					return fmt.Errorf(`internal error: %w`, err)
				}
				level[k] = deser
			}

			if len(level) == 0 {
				return &NoDataError{}
			}

			*result = level
			return nil
		}

		if err := json.Unmarshal(rawLevel, result); err != nil {
			return fmt.Errorf(`internal error: %w`, err)
		}

		return nil
	}

	if matchAll {
		results := make(map[string]any)

		for k, v := range node {
			entry := entry{key: k, value: v}
			if ok, err := matchesReadConstraints(acc, entry, constraints); err != nil {
				return err
			} else if !ok {
				continue
			}

			level, err := unmarshalLevel(accessors, index, v)
			if err != nil {
				if errors.As(err, new(*noContainerError)) {
					// ignore entries that don't map to containers since the path expects
					// more nested levels (this isn't the last path sub-key)
					continue
				}
				return err
			}

			// walk the path under all possible values, only return an error if no value
			// is found under any path
			var res any
			if err := get(accessors, index+1, level, constraints, &res); err != nil {
				if errors.Is(err, &NoDataError{}) {
					continue
				}
			}

			if res != nil {
				results[k] = res
			}
		}

		if len(results) == 0 {
			return &NoDataError{}
		}

		*result = results
		return nil
	}

	level, err := unmarshalLevel(accessors, index, rawLevel)
	if err != nil {
		return err
	}

	return get(accessors, index+1, level, constraints, result)
}

// getList traverses node (a decoded JSON list) and, depending on the path being
// followed, does one of the following:
//   - decodes a value from it into the result parameter
//   - decodes all list elements, if the path ends in an unmatched placeholder
//   - goes into one specific sub-path and recurses into get()
//   - goes into potentially many sub-paths and accumulates the results, if the
//     current path sub-key is an unmatched placeholder
func getList(accessors []Accessor, keyIndex int, list []json.RawMessage, constraints map[string]any, result *any) error {
	acc := accessors[keyIndex]

	var matchAll bool
	listIndex := -1
	if acc.Type() == ListIndexType {
		listIndex, _ = strconv.Atoi(acc.Name())
		if listIndex >= len(list) {
			return &NoDataError{}
		}

		if ok, err := fieldFiltersMatchReadConstraints(acc, list[listIndex], constraints); err != nil {
			return err
		} else if !ok {
			return &NoDataError{}
		}
	} else if acc.Type() == IndexPlaceholderType {
		matchAll = true
	} else {
		pathPrefix := JoinAccessors(accessors[:keyIndex])
		return fmt.Errorf("cannot use %q to index list at path %q", acc.Access(), pathPrefix)
	}

	// read the final value
	if keyIndex == len(accessors)-1 {
		if matchAll {
			// request ends in placeholder so return map to all values (but unmarshal the rest first)
			var level []any
			for _, v := range list {
				if ok, err := fieldFiltersMatchReadConstraints(acc, v, constraints); err != nil {
					return err
				} else if !ok {
					// filter out this value
					continue
				}

				var deser any
				if err := json.Unmarshal(v, &deser); err != nil {
					return fmt.Errorf(`internal error: %w`, err)
				}
				level = append(level, deser)
			}

			if len(level) == 0 {
				return &NoDataError{}
			}

			*result = level
			return nil
		}

		if err := json.Unmarshal(list[listIndex], result); err != nil {
			return fmt.Errorf(`internal error: %w`, err)
		}

		return nil
	}

	if matchAll {
		var hasData bool
		results := make([]any, 0, len(list))

		for _, el := range list {
			if ok, err := fieldFiltersMatchReadConstraints(acc, el, constraints); err != nil {
				return err
			} else if !ok {
				// filter out this value
				continue
			}

			level, err := unmarshalLevel(accessors, keyIndex+1, el)
			if err != nil {
				if errors.As(err, new(*noContainerError)) {
					// ignore entries that don't map to containers since the path expects
					// more nested levels, since we're not at the last sub-key
					continue
				}
				return err
			}

			// walk the path under all possible values, only return an error if no value
			// is found under any path
			var res any
			if err := get(accessors, keyIndex+1, level, constraints, &res); err != nil {
				if errors.Is(err, &NoDataError{}) {
					// add a nil to maintain the order of nested results. When merging
					// we'll check for nil values and skip them
					results = append(results, nil)
					continue
				}

				return err
			}

			hasData = true
			results = append(results, res)
		}

		if !hasData {
			return &NoDataError{}
		}

		*result = results
		return nil
	}

	// decode the next level
	level, err := unmarshalLevel(accessors, keyIndex, list[listIndex])
	if err != nil {
		return err
	}

	return get(accessors, keyIndex+1, level, constraints, result)
}

type entry struct {
	key   string
	value json.RawMessage
}

func matchesReadConstraints(acc Accessor, e entry, constraints map[string]any) (bool, error) {
	if !constrainSubkeyPlaceholder(acc, e.key, constraints) {
		return false, nil
	}
	return fieldFiltersMatchReadConstraints(acc, e.value, constraints)
}

func matchesWriteConstraints(acc Accessor, e entry, constraints map[string]any) (bool, error) {
	if !constrainSubkeyPlaceholder(acc, e.key, constraints) {
		return false, nil
	}
	return fieldFiltersMatchWriteConstraints(acc, e.value, constraints)
}

func constrainSubkeyPlaceholder(acc Accessor, key string, constraints map[string]any) bool {
	if acc.Type() != KeyPlaceholderType {
		// filter doesn't apply
		return true
	}

	constrained, ok := constraints[acc.Name()]
	if !ok {
		// no constraint for this placeholder
		return true
	}

	strVal, isStr := constrained.(string)
	return isStr && key == strVal
}

// fieldFiltersMatchReadConstraints reports whether a value should be returned
// by a read. When reading non-maps to which filters don't apply, we consider
// them a "match" (i.e., we don't filter them out) and keep them in the end result.
func fieldFiltersMatchReadConstraints(acc Accessor, val json.RawMessage, constraints map[string]any) (bool, error) {
	return fieldFiltersMatchConstraints(acc, val, constraints, true)
}

// fieldFiltersMatchWriteConstraints reports whether a value may be selected for
// a write or removal. When writing non-maps, to which filters don't apply, we
// don't consider them a match because we don't want to overwrite or remove them.
func fieldFiltersMatchWriteConstraints(acc Accessor, val json.RawMessage, constraints map[string]any) (bool, error) {
	return fieldFiltersMatchConstraints(acc, val, constraints, false)
}

func fieldFiltersMatchConstraints(acc Accessor, val json.RawMessage, constraints map[string]any, matchNonMap bool) (bool, error) {
	filters := acc.FieldFilters()
	if len(filters) == 0 || len(constraints) == 0 {
		// no filters to apply to this value
		return true, nil
	}

	var mapVal map[string]json.RawMessage
	if err := json.Unmarshal(val, &mapVal); err != nil {
		if _, ok := err.(*json.UnmarshalTypeError); ok {
			// Field filters are inapplicable to non-map values when reading, but
			// constrained removals require a positive match before resolving a path.
			for _, filterName := range filters {
				if _, constrained := constraints[filterName]; constrained {
					return matchNonMap, nil
				}
			}
			return true, nil
		}
		return false, fmt.Errorf(`internal error: %w`, err)
	}

	for field, filterName := range filters {
		constrVal, ok := constraints[filterName]
		if !ok {
			// no constraint value was provided for this filter, ignore
			continue
		}

		if _, ok := mapVal[field]; !ok {
			// the value doesn't contain the field, so it cannot match its constraint
			return false, nil
		}

		// unmarshal the field value based on the constraint type
		var fieldVal any
		if err := json.Unmarshal(mapVal[field], &fieldVal); err != nil {
			return false, fmt.Errorf(`internal error: %w`, err)
		}

		// non-scalar constraints should've been rejected before this but use
		// DeepEqual anyway to be defensive
		if !reflect.DeepEqual(fieldVal, constrVal) {
			// the filtered field doesn't match the provided constraint, filter out the map
			return false, nil
		}
	}

	return true, nil
}

// noContainerError is used when the traversal logic expected some JSON to
// be decodable into a container type (based on the path its following) but it
// it couldn't unmarshal it into a map or list.
type noContainerError struct {
	path       string
	actualType string
}

func (e *noContainerError) Error() string {
	return fmt.Sprintf("cannot decode databag at path %q: expected container type but got %v", e.path, e.actualType)
}

func newNoContainerError(path, actualType string) *noContainerError {
	return &noContainerError{
		path:       path,
		actualType: actualType,
	}
}

// unmarshalLevel decodes rawLevel into whatever container type it represents
// (list or map). It returns a noContainerError if the raw JSON can't be
// unmarshalled to either container type. The index should indicate the index
// of the accessor for the rawLevel. If accessors is empty, then index should be -1.
func unmarshalLevel(accessors []Accessor, index int, rawLevel json.RawMessage) (any, error) {
	var mapLevel map[string]json.RawMessage
	if err := jsonutil.DecodeWithNumber(bytes.NewReader(rawLevel), &mapLevel); err != nil {
		_, ok := err.(*json.UnmarshalTypeError)
		if !ok {
			return nil, err
		}

		// next level isn't an object, try list
		var listLevel []json.RawMessage
		if err := jsonutil.DecodeWithNumber(bytes.NewReader(rawLevel), &listLevel); err != nil {
			// also isn't list so we can't traverse it as expected -> error
			uErr, ok := err.(*json.UnmarshalTypeError)
			if ok {
				pathPrefix := JoinAccessors(accessors[:index+1])
				return nil, newNoContainerError(pathPrefix, uErr.Value)
			}
			return nil, err
		}

		return listLevel, nil
	}

	return mapLevel, nil
}

// Set takes a list of accessors, parsed from a path, and a value to set at that
// location. If the value is nil, the entry is removed.
func (s JSONDatabag) Set(accessors []Accessor, value any) error {
	var err error
	if value != nil {
		_, err = set(accessors, 0, s, value)
	} else {
		_, err = unset(accessors, 0, s)
	}
	return err
}

func removeNilValues(value any) any {
	level, ok := value.(map[string]any)
	if !ok {
		return value
	}

	for k, v := range level {
		if v == nil {
			delete(level, k)
			continue
		}

		level[k] = removeNilValues(v)
	}

	return level
}

// PruneEmpty removes empty lists and maps left empty by previous set/unset
// operations (see the comment in view.Set for why this must happen).
func (s JSONDatabag) PruneEmpty() error {
	for k, v := range s {
		pruned, err := removeEmptyContainers(v)
		if err != nil {
			return err
		}

		if pruned == nil {
			delete(s, k)
		} else {
			s[k] = pruned
		}
	}

	return nil
}

func removeEmptyContainers(raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		if !errors.As(err, new(*json.UnmarshalTypeError)) {
			return nil, err
		}
	} else if obj != nil {
		for k, v := range obj {
			pruned, err := removeEmptyContainers(v)
			if err != nil {
				return nil, err
			}

			if pruned == nil {
				delete(obj, k)
			} else {
				obj[k] = pruned
			}
		}

		if len(obj) == 0 {
			return nil, nil
		}
		return json.Marshal(obj)
	}

	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		if !errors.As(err, new(*json.UnmarshalTypeError)) {
			return nil, err
		}
	} else if list != nil {
		wi := 0
		for _, v := range list {
			pruned, err := removeEmptyContainers(v)
			if err != nil {
				return nil, err
			}

			if pruned == nil {
				// drop the element that holds no data
				continue
			}
			list[wi] = pruned
			wi++
		}

		list = list[:wi]
		if len(list) == 0 {
			return nil, nil
		}
		return json.Marshal(list)
	}

	// not a container so leave it as is
	return raw, nil
}

func set(accessors []Accessor, index int, node any, value any) (json.RawMessage, error) {
	// the first level will be typed as JSONDatabag so we have to convert it
	if bag, ok := node.(JSONDatabag); ok {
		node = map[string]json.RawMessage(bag)
	}

	if obj, ok := node.(map[string]json.RawMessage); ok {
		return setMap(accessors, index, obj, value)
	} else if list, ok := node.([]json.RawMessage); ok {
		return setList(accessors, index, list, value)
	}

	// should be impossible since we handle terminal cases in the type specific functions
	path := JoinAccessors(accessors[:index+1])
	return nil, fmt.Errorf("internal error: expected level %q to be map or list but got %T", path, node)
}

func setMap(accessors []Accessor, index int, node map[string]json.RawMessage, value any) (json.RawMessage, error) {
	acc := accessors[index]
	if acc.Type() != MapKeyType {
		pathPrefix := JoinAccessors(accessors[:index])
		return nil, fmt.Errorf("cannot use %q to access map at path %q", acc.Access(), pathPrefix)
	}

	if index == len(accessors)-1 {
		// remove nil values that may be nested in the value
		value = removeNilValues(value)

		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}

		node[acc.Name()] = data
		return json.Marshal(node)
	}

	var level any
	rawLevel, ok := node[acc.Name()]
	if ok {
		var err error
		level, err = unmarshalLevel(accessors, index+1, rawLevel)
		if err != nil {
			if !errors.As(err, new(*noContainerError)) {
				return nil, err
			}
			// stored value wasn't map but new write expects one so overwrite value.
			// Shouldn't be possible if schema stays the same but let's be robust in
			// case schema is evolved in a way that overwrites previous paths
		}
	}

	// next level doesn't exist yet or isn't right type so overwrite
	if level == nil {
		nextKey := accessors[index+1]
		level = emptyContainerForType(nextKey)
	}

	rawLevel, err := set(accessors, index+1, level, value)
	if err != nil {
		return nil, err
	}

	node[acc.Name()] = rawLevel
	return json.Marshal(node)
}

func setList(accessors []Accessor, accIndex int, list []json.RawMessage, value any) (json.RawMessage, error) {
	acc := accessors[accIndex]
	if acc.Type() != ListIndexType {
		pathPrefix := JoinAccessors(accessors[:accIndex])
		return nil, fmt.Errorf("cannot use %q to index list at path %q", acc.Access(), pathPrefix)
	}

	listIndex, _ := strconv.Atoi(acc.Name())
	// note that the index can exceed the list length by 1 (in which case we
	// append the entry, extending the list)
	if listIndex > len(list) {
		curPath := JoinAccessors(accessors[:accIndex+1])
		return nil, fmt.Errorf("cannot access %q: list has length %d", curPath, len(list))
	}

	if accIndex == len(accessors)-1 {
		// remove nil values that may be nested in the value
		value = removeNilValues(value)
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}

		if listIndex == len(list) {
			list = append(list, data)
		} else {
			list[listIndex] = data
		}
		return json.Marshal(list)
	}

	var level any
	// if we're setting new element to list there's no value to unmarshal
	if listIndex < len(list) {
		var err error
		level, err = unmarshalLevel(accessors, accIndex+1, list[listIndex])
		if err != nil {
			if !errors.As(err, new(*noContainerError)) {
				return nil, err
			}
			// stored value isn't container but path expects one so overwrite value.
			// Shouldn't be possible if schema stays the same but let's be robust in
			// case schema is evolved in way that overwrites previous paths
		}
	}

	// if we're adding a new nested level or overriding a previous one, create it
	// according to whether the path expects a map or list
	if level == nil {
		nextAcc := accessors[accIndex+1]
		level = emptyContainerForType(nextAcc)
	}

	rawLevel, err := set(accessors, accIndex+1, level, value)
	if err != nil {
		return nil, err
	}

	if listIndex == len(list) {
		list = append(list, rawLevel)
	} else {
		list[listIndex] = rawLevel
	}
	return json.Marshal(list)
}

func emptyContainerForType(acc Accessor) any {
	if acc.Type() == KeyPlaceholderType || acc.Type() == MapKeyType {
		return map[string]json.RawMessage{}
	}
	return []json.RawMessage{}
}

// Unset takes a list of accessors, parsed from a path, and removes the value
// they lead to. Field filters on the accessors are ignored: constrained removals
// are resolved to concrete paths (with filters already applied) before being
// applied.
func (s JSONDatabag) Unset(accessors []Accessor) error {
	_, err := unset(accessors, 0, s)
	return err
}

func unset(accessors []Accessor, index int, node any) (json.RawMessage, error) {
	// the first level will be typed as JSONDatabag so we have to convert it
	if bag, ok := node.(JSONDatabag); ok {
		node = map[string]json.RawMessage(bag)
	}

	if obj, ok := node.(map[string]json.RawMessage); ok {
		return unsetMap(accessors, index, obj)
	} else if list, ok := node.([]json.RawMessage); ok {
		return unsetList(accessors, index, list)
	}

	// should be impossible since we handle terminal cases in the type specific functions
	path := JoinAccessors(accessors[:index+1])
	return nil, fmt.Errorf("internal error: expected level %q to be map or list but got %T", path, node)
}

func unsetMap(accessors []Accessor, index int, node map[string]json.RawMessage) (json.RawMessage, error) {
	// NOTE: we don't remove the entire map even if we left it empty because that
	// might impact matched set/unsets of subsequent lists. This is pruned after
	// all matches are serviced (see View.Set/Unset).
	acc := accessors[index]
	pathPrefix := JoinAccessors(accessors[:index])
	if acc.Type() != MapKeyType && acc.Type() != KeyPlaceholderType {
		return nil, fmt.Errorf("cannot use %q to access map at path %q", acc.Access(), pathPrefix)
	}

	if index == len(accessors)-1 {
		if acc.Type() == KeyPlaceholderType {
			if index == 0 {
				// if we're unsetting the top level we can't replace the entire object,
				// we must unset each key
				for k := range node {
					delete(node, k)
				}
			} else {
				// for any other level, it's more efficient to replace the map entirely
				node = map[string]json.RawMessage{}
			}
		} else {
			delete(node, acc.Name())
		}

		return json.Marshal(node)
	}

	unsetKey := func(level map[string]json.RawMessage, key string) error {
		nextLevelRaw, ok := level[key]
		if !ok {
			return nil
		}

		nextLevel, err := unmarshalLevel(accessors, index+1, nextLevelRaw)
		if err != nil {
			return err
		}

		updated, err := unset(accessors, index+1, nextLevel)
		if err != nil {
			return err
		}

		// update the map with the sublevel which may have changed
		level[key] = updated

		return nil
	}

	if acc.Type() == KeyPlaceholderType {
		for k := range node {
			if err := unsetKey(node, k); err != nil {
				return nil, err
			}
		}
	} else {
		if err := unsetKey(node, acc.Name()); err != nil {
			return nil, err
		}
	}

	return json.Marshal(node)
}

func unsetList(accessors []Accessor, accIndex int, node []json.RawMessage) (json.RawMessage, error) {
	// NOTE: we don't remove the entire list even if we left it empty because
	// that might impact matched set/unsets of subsequent list items. This is
	// pruned after all matches are serviced (see View.Set/Unset).
	acc := accessors[accIndex]
	pathPrefix := JoinAccessors(accessors[:accIndex])
	if acc.Type() != ListIndexType && acc.Type() != IndexPlaceholderType {
		return nil, fmt.Errorf("cannot use %q to index list at path %q", acc.Access(), pathPrefix)
	}

	if accIndex == len(accessors)-1 {
		if acc.Type() == IndexPlaceholderType {
			node = node[:0]
			return json.Marshal(node)
		}

		i, _ := strconv.Atoi(acc.Name())
		if i < len(node) {
			node = append(node[:i], node[i+1:]...)
		}

		return json.Marshal(node)
	}

	unsetIndex := func(list []json.RawMessage, index int) (json.RawMessage, error) {
		nextLevel, err := unmarshalLevel(accessors, accIndex+1, list[index])
		if err != nil {
			return nil, err
		}

		return unset(accessors, accIndex+1, nextLevel)
	}

	if acc.Type() == IndexPlaceholderType {
		for i := range node {
			updated, err := unsetIndex(node, i)
			if err != nil {
				return nil, err
			}

			node[i] = updated
		}
	} else {
		i, _ := strconv.Atoi(acc.Name())
		if i >= len(node) {
			// nothing to remove
			return json.Marshal(node)
		}

		updated, err := unsetIndex(node, i)
		if err != nil {
			return nil, err
		}

		node[i] = updated
	}

	return json.Marshal(node)
}

type ResolveOptions struct {
	// SkipMissing makes Resolve return nil if the entire path cannot be followed.
	// If set to false, the paths are still returned if the constraints are
	// matched (used for writes, as the value can create those paths).
	SkipMissing bool
}

// ResolveRemoval returns the stored data's concrete paths selected by accessors
// and pruned by filters that could be removed. If the path cannot be completely
// traversed, it returns nil (as there is nothing to remove). Duplicate and
// descendant paths are not removed and no particular order is guaranteed.
// The databag is not modified.
func (s JSONDatabag) ResolveRemoval(accessors []Accessor, constraints map[string]any) ([][]Accessor, error) {
	var resolved [][]Accessor
	opts := ResolveOptions{SkipMissing: true}
	err := resolvePaths(accessors, 0, s, constraints, nil, &resolved, opts)
	if err != nil {
		return nil, err
	}
	return resolved, nil
}

// ResolveWrite returns the stored data's concrete paths selected by accessors
// and pruned by filters up to the second index placeholder (see adjustListWrites
// for why). The same caveats as in ResolveRemoval apply.
func (s JSONDatabag) ResolveWrite(accessors []Accessor, constraints map[string]any) ([][]Accessor, error) {
	selectionIndex := -1
	for i, acc := range accessors {
		if acc.Type() == IndexPlaceholderType {
			selectionIndex = i
			break
		}
	}

	// when resolving entries of a list we include any accessors up to the next
	// list that have filters because they may remove the item. The rest of the
	// paths doesn't need to exist because the write may be creating it
	if selectionIndex != -1 {
		selectionEnd := selectionIndex + 1
		for i := selectionIndex + 1; i < len(accessors); i++ {
			if accessors[i].Type() == IndexPlaceholderType {
				break
			}
			for _, parameter := range accessors[i].FieldFilters() {
				if _, supplied := constraints[parameter]; supplied {
					selectionEnd = i + 1
				}
			}
		}

		accessors = accessors[:selectionEnd]
	}

	opts := ResolveOptions{
		SkipMissing: false,
	}
	var resolved [][]Accessor
	if err := resolvePaths(accessors, 0, s, constraints, nil, &resolved, opts); err != nil {
		return nil, err
	}

	if selectionIndex == -1 {
		return resolved, nil
	}

	// filter out paths that are descendants of the same list. We only care which
	// items of the list have data that can be replaced
	seen := make(map[string]bool)
	selected := make([][]Accessor, 0)
	for _, path := range resolved {
		path = path[:selectionIndex+1]
		key := JoinAccessors(path)
		if !seen[key] {
			seen[key] = true
			selected = append(selected, path)
		}
	}

	return selected, nil
}

func resolvePaths(accessors []Accessor, index int, node any, constraints map[string]any, curPath []Accessor, resolved *[][]Accessor, opts ResolveOptions) error {
	if bag, ok := node.(JSONDatabag); ok {
		node = map[string]json.RawMessage(bag)
	}

	if obj, ok := node.(map[string]json.RawMessage); ok {
		return resolveMapPaths(accessors, index, obj, constraints, curPath, resolved, opts)
	} else if list, ok := node.([]json.RawMessage); ok {
		return resolveListPaths(accessors, index, list, constraints, curPath, resolved, opts)
	}

	pathPrefix := JoinAccessors(accessors[:index+1])
	return fmt.Errorf("internal error: expected level %q to be map or list but got %T", pathPrefix, node)
}

// resolveMissingPath resolves a path for which there is no data, if it's already
// concrete. If there are any placeholders, it returns nil as they cannot be
// made concrete from the stored data.
func resolveMissingPath(accessors []Accessor, index int, constraints map[string]any, curPath []Accessor) []Accessor {
	for _, acc := range accessors[index:] {
		if isPlaceholderAccessor(acc) {
			return nil
		}

		// if there are any placeholders or constraints to fulfill, we cannot follow
		// this path
		for _, parameter := range acc.FieldFilters() {
			if _, supplied := constraints[parameter]; supplied {
				return nil
			}
		}
	}

	path := make([]Accessor, len(curPath), len(curPath)+len(accessors)-index)
	copy(path, curPath)
	for _, acc := range accessors[index:] {
		if acc.Type() == MapKeyType {
			path = append(path, newKey(acc.Name(), nil))
		} else {
			path = append(path, newIndex(acc.Name(), nil))
		}
	}
	return path
}

func resolveMapPaths(accessors []Accessor, index int, node map[string]json.RawMessage, constraints map[string]any, curPath []Accessor, resolved *[][]Accessor, opts ResolveOptions) error {
	acc := accessors[index]
	pathPrefix := JoinAccessors(accessors[:index])
	if acc.Type() != MapKeyType && acc.Type() != KeyPlaceholderType {
		return fmt.Errorf("cannot use %q to access map at path %q", acc.Access(), pathPrefix)
	}

	if index == len(accessors)-1 {
		if acc.Type() == KeyPlaceholderType {
			for k := range node {
				matches, err := matchesWriteConstraints(acc, entry{key: k, value: node[k]}, constraints)
				if err != nil {
					return err
				}
				if matches {
					*resolved = append(*resolved, appendAccessor(curPath, newKey(k, nil)))
				}
			}
			return nil
		}

		raw, ok := node[acc.Name()]
		if !ok {
			if !opts.SkipMissing {
				if path := resolveMissingPath(accessors, index, constraints, curPath); path != nil {
					*resolved = append(*resolved, path)
				}
			}
			return nil
		}

		matches, err := matchesWriteConstraints(acc, entry{key: acc.Name(), value: raw}, constraints)
		if err != nil {
			return err
		}
		if matches {
			*resolved = append(*resolved, appendAccessor(curPath, newKey(acc.Name(), nil)))
		}
		return nil
	}

	resolveKey := func(key string) error {
		nextLevelRaw, ok := node[key]
		if !ok {
			if !opts.SkipMissing {
				if path := resolveMissingPath(accessors, index, constraints, curPath); path != nil {
					*resolved = append(*resolved, path)
				}
			}
			return nil
		}

		matches, err := matchesWriteConstraints(acc, entry{key: key, value: nextLevelRaw}, constraints)
		if err != nil {
			return err
		}
		if !matches {
			return nil
		}

		nextLevel, err := unmarshalLevel(accessors, index+1, nextLevelRaw)
		if err != nil {
			return err
		}
		path := appendAccessor(curPath, newKey(key, nil))
		return resolvePaths(accessors, index+1, nextLevel, constraints, path, resolved, opts)
	}

	if acc.Type() == KeyPlaceholderType {
		for k := range node {
			if err := resolveKey(k); err != nil {
				if errors.As(err, new(*noContainerError)) {
					continue
				}
				return err
			}
		}
	} else {
		if err := resolveKey(acc.Name()); err != nil {
			return err
		}
	}

	return nil
}

func resolveListPaths(accessors []Accessor, accIndex int, node []json.RawMessage, constraints map[string]any, curPath []Accessor, resolved *[][]Accessor, opts ResolveOptions) error {
	acc := accessors[accIndex]
	pathPrefix := JoinAccessors(accessors[:accIndex])
	if acc.Type() != ListIndexType && acc.Type() != IndexPlaceholderType {
		return fmt.Errorf("cannot use %q to index list at path %q", acc.Access(), pathPrefix)
	}

	if accIndex == len(accessors)-1 {
		if acc.Type() == IndexPlaceholderType {
			for i, raw := range node {
				matches, err := matchesWriteConstraints(acc, entry{value: raw}, constraints)
				if err != nil {
					return err
				}
				if matches {
					*resolved = append(*resolved, appendAccessor(curPath, newIndex(strconv.Itoa(i), nil)))
				}
			}
			return nil
		}

		i, _ := strconv.Atoi(acc.Name())
		if i >= len(node) {
			return nil
		}

		matches, err := matchesWriteConstraints(acc, entry{value: node[i]}, constraints)
		if err != nil {
			return err
		}
		if matches {
			*resolved = append(*resolved, appendAccessor(curPath, newIndex(strconv.Itoa(i), nil)))
		}
		return nil
	}

	resolveIndex := func(i int) error {
		matches, err := matchesWriteConstraints(acc, entry{value: node[i]}, constraints)
		if err != nil {
			return err
		}
		if !matches {
			return nil
		}

		nextLevel, err := unmarshalLevel(accessors, accIndex+1, node[i])
		if err != nil {
			return err
		}
		path := appendAccessor(curPath, newIndex(strconv.Itoa(i), nil))
		return resolvePaths(accessors, accIndex+1, nextLevel, constraints, path, resolved, opts)
	}

	if acc.Type() == IndexPlaceholderType {
		for i := range node {
			if err := resolveIndex(i); err != nil {
				if errors.As(err, new(*noContainerError)) {
					continue
				}
				return err
			}
		}
	} else {
		i, _ := strconv.Atoi(acc.Name())
		if i >= len(node) {
			return nil
		}
		if err := resolveIndex(i); err != nil {
			return err
		}
	}

	return nil
}

// appendAccessor new path with the additional accessor appended, backed by a
// new array.
func appendAccessor(path []Accessor, acc Accessor) []Accessor {
	newPath := make([]Accessor, len(path)+1)
	copy(newPath, path)
	newPath[len(path)] = acc
	return newPath
}

// canonicalizeRemovals deduplicates removal paths, drops paths that are
// descendants of another path and orders the result so that list elements are
// removed from the highest index down. This keeps later removals from being
// affected by index shifts caused by earlier ones.
func canonicalizeRemovals(paths [][]Accessor) [][]Accessor {
	seen := make(map[string]bool, len(paths))
	unique := make([][]Accessor, 0, len(paths))
	for _, path := range paths {
		joined := JoinAccessors(path)
		if seen[joined] {
			continue
		}

		seen[joined] = true
		unique = append(unique, path)
	}

	kept := make([][]Accessor, 0, len(unique))
	for _, path := range unique {
		hasAncestor := false
		for i := 1; i < len(path); i++ {
			if seen[JoinAccessors(path[:i])] {
				hasAncestor = true
				break
			}
		}

		if !hasAncestor {
			kept = append(kept, path)
		}
	}

	sort.SliceStable(kept, func(i, j int) bool {
		return removePathBefore(kept[i], kept[j])
	})

	return kept
}

// removePathBefore reports whether x should be removed before y. List indexes
// are ordered from highest to lowest so that removing one element doesn't shift
// the position of another that still has to be removed.
func removePathBefore(x, y []Accessor) bool {
	minLen := len(x)
	if len(y) < minLen {
		minLen = len(y)
	}

	for i := 0; i < minLen; i++ {
		xAcc, yAcc := x[i], y[i]
		if xAcc.Type() == ListIndexType && yAcc.Type() == ListIndexType {
			xNum, _ := strconv.Atoi(xAcc.Name())
			yNum, _ := strconv.Atoi(yAcc.Name())
			if xNum != yNum {
				return xNum > yNum
			}
			continue
		}

		if xAcc.Name() != yAcc.Name() {
			// doesn't affect removal order. Any order is fine
			return xAcc.Name() < yAcc.Name()
		}
	}

	return len(x) > len(y)
}

// Data returns all of the bag's data encoded in JSON.
func (s JSONDatabag) Data() ([]byte, error) {
	return json.Marshal(s)
}

// Copy returns a copy of the databag.
func (s JSONDatabag) Copy() JSONDatabag {
	toplevel := map[string]json.RawMessage(s)
	copy := make(map[string]json.RawMessage, len(toplevel))

	for k, v := range toplevel {
		copy[k] = v
	}

	return JSONDatabag(copy)
}

// JSONSchema is the Schema implementation corresponding to JSONDatabag and it's
// able to validate its data.
type JSONSchema struct{}

// NewJSONSchema returns a Schema able to validate a JSONDatabag's data.
func NewJSONSchema() JSONSchema {
	return JSONSchema{}
}

// Validate validates that the specified data can be encoded into JSON.
func (s JSONSchema) Validate(jsonData []byte) error {
	// the top-level is always an object
	var data map[string]json.RawMessage
	return json.Unmarshal(jsonData, &data)
}

// SchemaAt always returns the JSONSchema.
func (v JSONSchema) SchemaAt(path []Accessor) ([]DatabagSchema, error) {
	return []DatabagSchema{v}, nil
}

func (v JSONSchema) Type() SchemaType                 { return Any }
func (v JSONSchema) Ephemeral() bool                  { return false }
func (v JSONSchema) NestedEphemeral() bool            { return false }
func (v JSONSchema) Visibility() Visibility           { return DefaultVisibility }
func (v JSONSchema) NestedVisibility(Visibility) bool { return false }
func (v JSONSchema) PruneByVisibility(_ []Accessor, _ []Visibility, data []byte) ([]byte, error) {
	return data, nil
}
