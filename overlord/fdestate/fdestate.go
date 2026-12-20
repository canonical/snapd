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
package fdestate

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/gadget/device"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/overlord/fdestate/backend"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/secboot"
)

var (
	secbootGetPrimaryKeyDigest    = secboot.GetPrimaryKeyDigest
	secbootVerifyPrimaryKeyDigest = secboot.VerifyPrimaryKeyDigest
	secbootGetPCRHandle           = secboot.GetPCRHandle
	secbootGetDALockoutInfo       = secboot.GetDALockoutInfo
)

// Model is a json serializable secboot.ModelForSealing
type Model struct {
	SeriesValue    string             `json:"series"`
	BrandIDValue   string             `json:"brand-id"`
	ModelValue     string             `json:"model"`
	ClassicValue   bool               `json:"classic"`
	GradeValue     asserts.ModelGrade `json:"grade"`
	SignKeyIDValue string             `json:"sign-key-id"`
}

// Series implements secboot.ModelForSealing.Series
func (m *Model) Series() string {
	return m.SeriesValue
}

// BrandID implements secboot.ModelForSealing.BrandID
func (m *Model) BrandID() string {
	return m.BrandIDValue
}

// Model implements secboot.ModelForSealing.Model
func (m *Model) Model() string {
	return m.ModelValue
}

// Classic implements secboot.ModelForSealing.Classic
func (m *Model) Classic() bool {
	return m.ClassicValue
}

// Grade implements secboot.ModelForSealing.Grade
func (m *Model) Grade() asserts.ModelGrade {
	return m.GradeValue
}

// SignKeyID implements secboot.ModelForSealing.SignKeyID
func (m *Model) SignKeyID() string {
	return m.SignKeyIDValue
}

func newModel(m secboot.ModelForSealing) *Model {
	return &Model{
		SeriesValue:    m.Series(),
		BrandIDValue:   m.BrandID(),
		ModelValue:     m.Model(),
		ClassicValue:   m.Classic(),
		GradeValue:     m.Grade(),
		SignKeyIDValue: m.SignKeyID(),
	}
}

var _ secboot.ModelForSealing = (*Model)(nil)

// KeyslotRoleParameters stores upgradeable parameters for a keyslot role
type KeyslotRoleParameters struct {
	// Models are the optional list of approved models
	Models []*Model `json:"models,omitempty"`
	// BootModes are the optional list of approved modes (run, recover, ...)
	BootModes []string `json:"boot-modes,omitempty"`
	// TPM2PCRProfile is an optional serialized PCR profile
	TPM2PCRProfile secboot.SerializedPCRProfile `json:"tpm2-pcr-profile,omitempty"`
}

// KeyslotRoleInfo stores information about a key slot role
type KeyslotRoleInfo struct {
	// PrimaryKeyID is the ID for the primary key found in
	// PrimaryKeys field of FdeState
	PrimaryKeyID int `json:"primary-key-id"`
	// Parameters is indexed by container role name
	Parameters map[string]KeyslotRoleParameters `json:"params,omitempty"`
	// TPM2PCRPolicyRevocationCounter is the handle for the TPM
	// policy revocation counter.  A value of 0 means it is not
	// set.
	TPM2PCRPolicyRevocationCounter uint32 `json:"tpm2-pcr-policy-revocation-counter,omitempty"`
}

// KeyDigest stores a Digest(key, salt) of a key
// TODO:FDEM: take what is implemented in secboot
type KeyDigest struct {
	// Algorithm is the algorithm for
	Algorithm secboot.HashAlg `json:"alg"`
	// Salt is the salt for the Digest digest
	Salt []byte `json:"salt"`
	// Digest is the result of `Digest(key, salt)`
	Digest []byte `json:"digest"`
}

const defaultHashAlg = crypto.SHA256

func getPrimaryKeyDigest(devicePath string) (KeyDigest, error) {
	salt, digest, err := secbootGetPrimaryKeyDigest(devicePath, crypto.Hash(defaultHashAlg))
	if err != nil {
		return KeyDigest{}, err
	}

	return KeyDigest{
		Algorithm: secboot.HashAlg(defaultHashAlg),
		Salt:      salt,
		Digest:    digest,
	}, nil
}

func (kd *KeyDigest) verifyPrimaryKeyDigest(devicePath string) (bool, error) {
	return secbootVerifyPrimaryKeyDigest(devicePath, crypto.Hash(kd.Algorithm), kd.Salt, kd.Digest)
}

// PrimaryKeyInfo provides information about a primary key that is used to manage key slots
type PrimaryKeyInfo struct {
	Digest KeyDigest `json:"digest"`
}

// FdeState is the root persistent FDE state
type FdeState struct {
	// PrimaryKeys are the keys on the system. Key with ID 0 is
	// reserved for snapd and is populated on first boot. Other
	// IDs are for externally managed keys.
	// If key 0 is not present, we are on a legacy system that
	// does not have a primary key. We are then in one of these cases:
	//  * v1 TPM keys are in used because an old snapd was used
	//    during installation.
	//  * snap-bootstrap in the kernel is old and does not provide
	//    a primary key in the keyring.
	PrimaryKeys map[int]PrimaryKeyInfo `json:"primary-keys"`

	// KeyslotRoles are all keyslot roles indexed by the role name
	KeyslotRoles map[string]KeyslotRoleInfo `json:"keyslot-roles"`

	// PendingExternalOperations keeps a list of changes that capture FDE
	// related operations running outside of snapd.
	PendingExternalOperations []externalOperation `json:"pending-external-operations"`

	// DALockoutRateLimit is a token bucket that rate-limits operations
	// which trial a credential against the sealed key (e.g. change-auth).
	// Each token represents one permitted credential trial; a token is
	// consumed before an attempt and reclaimed on success, so only failed
	// attempts deplete the bucket. It mirrors the TPM Dictionary Attack (DA)
	// lockout parameters so that snapd never lets enough failed attempts
	// through to trip actual hardware DA lockout. A zero-value bucket is
	// treated as full.
	DALockoutRateLimit *daLockoutRateLimit `json:"da-lockout-rate-limit"`
}

const (
	// daLockoutMaxTokens is the maximum number of tries snapd allows before
	// throttling. It is kept below the TPM's maximum number of tries (32)
	// (see secboot tpm2/provisioning.go).
	daLockoutMaxTokens = 16
	// daLockoutRefillInterval is the TPM DA lockout recoveryTime (7200s), i.e.
	// the interval at which the TPM lockout counter is decremented by 1 (see
	// secboot tpm2/provisioning.go). It is only used to approximate the
	// retry-after hint returned when throttled.
	daLockoutRefillInterval = 2 * time.Hour
	// daLockoutSyncInterval is the interval at which the DA lockout rate limiter is
	// synchronized with the actual TPM DA lockout counter. This avoids an unprivileged
	// user from spamming snapd by doing expensive syncs with the TPM.
	daLockoutSyncInterval = 5 * time.Minute
)

// daLockoutRateLimit is a token bucket mirroring the TPM DA lockout counter.
type daLockoutRateLimit struct {
	Tokens     int       `json:"tokens"`
	LastUpdate time.Time `json:"last-update"`

	BootID    string `json:"last-boot-id"`
	InLockout bool   `json:"in-lockout"`
}

func (rl *daLockoutRateLimit) syncNeeded(currentBootID string) bool {
	syncInterval := daLockoutSyncInterval
	if rl.InLockout {
		// If we are currently in lockout, we increase the sync interval to reduce
		// the frequency of expensive TPM syncs.
		syncInterval = daLockoutSyncInterval * 3
	}
	if elapsed := timeNow().Sub(rl.LastUpdate); elapsed >= syncInterval {
		return true
	}

	return rl.BootID != currentBootID
}

func initDALockoutRateLimit(currentBootID string) (*daLockoutRateLimit, error) {
	daLockoutInfo, err := secbootGetDALockoutInfo()
	if err != nil {
		return nil, err
	}

	tokens := daLockoutMaxTokens - int(daLockoutInfo.LockoutCounter)
	if tokens < 0 || daLockoutInfo.InLockout {
		tokens = 0
	}

	return &daLockoutRateLimit{
		Tokens:     tokens,
		LastUpdate: timeNow(),
		BootID:     currentBootID,
		InLockout:  daLockoutInfo.InLockout,
	}, nil
}

// consumeDALockoutToken lazily synchronizes the DA lockout token bucket with
// the TPM DA lockout counter and then consumes a single token. It must be
// called with the state lock held.
//
// If the bucket is empty a *DALockoutThrottledError is returned and no token
// is consumed.
func consumeDALockoutToken(st *state.State) error {
	var s FdeState
	if err := st.Get(fdeStateKey, &s); err != nil {
		return err
	}

	currentBootID, err := osutilBootID()
	if err != nil {
		return fmt.Errorf("cannot obtain current boot ID: %w", err)
	}

	bucket := s.DALockoutRateLimit
	if bucket == nil || bucket.syncNeeded(currentBootID) {
		bucket, err = initDALockoutRateLimit(currentBootID)
		if err != nil {
			return err
		}

		s.DALockoutRateLimit = bucket
		st.Set(fdeStateKey, &s)
	}

	if bucket.Tokens < 1 {
		// this is not exact retry-after time as it might be less, but a good approximation.
		return &DALockoutThrottledError{RetryAfter: bucket.LastUpdate.Add(daLockoutRefillInterval)}
	}

	bucket.Tokens--
	bucket.LastUpdate = timeNow()
	s.DALockoutRateLimit = bucket
	st.Set(fdeStateKey, &s)

	return nil
}

// reclaimDALockoutToken is called when a credential trial was successful
// and the consumed token should be returned to the bucket. It must be
// called with the state lock held.
func reclaimDALockoutToken(st *state.State) error {
	var s FdeState
	if err := st.Get(fdeStateKey, &s); err != nil {
		return err
	}

	bucket := s.DALockoutRateLimit
	if bucket == nil {
		// not initialized yet, do nothing
		return nil
	}

	bucket.Tokens++
	s.DALockoutRateLimit = bucket
	st.Set(fdeStateKey, &s)

	return nil
}

func MockSecbootGetDALockoutInfo(f func() (*secboot.DALockoutInfo, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking GetDALockoutInfo can be done only from tests")

	old := secbootGetDALockoutInfo
	secbootGetDALockoutInfo = f
	return func() {
		secbootGetDALockoutInfo = old
	}
}

const fdeStateKey = "fde"

// InitialState creates an initial state containing only information
// about the main primary key.
func InitialState(primaryKey []byte) (FdeState, error) {
	var s FdeState

	var saltArray [32]byte
	if _, err := rand.Read(saltArray[:]); err != nil {
		return s, err
	}

	h := hmac.New(defaultHashAlg.New, saltArray[:])
	h.Write(primaryKey)

	digest := KeyDigest{
		Algorithm: secboot.HashAlg(defaultHashAlg),
		Salt:      saltArray[:],
		Digest:    h.Sum(nil),
	}

	s.PrimaryKeys = map[int]PrimaryKeyInfo{
		0: {Digest: digest},
	}
	s.KeyslotRoles = map[string]KeyslotRoleInfo{
		"run": {
			PrimaryKeyID: 0,
		},
		"run+recover": {
			PrimaryKeyID: 0,
		},
		"recover": {
			PrimaryKeyID: 0,
		},
	}

	return s, nil
}

func initializeState(st *state.State) error {
	var s FdeState
	err := st.Get(fdeStateKey, &s)
	if err == nil {
		// TODO:FDEM: Do we need to do something in recover?
		return nil
	}

	if !errors.Is(err, state.ErrNoState) {
		return err
	}

	deviceCtx, err := snapstate.DeviceCtxForEnsure(st)
	if err != nil {
		return err
	}

	disks, err := getEncryptedContainers(st, deviceCtx)
	if err != nil {
		return fmt.Errorf("cannot get encrypted disks: %w", err)
	}

	s.PrimaryKeys = map[int]PrimaryKeyInfo{}
	// Note that Parameters will be updated on first update
	s.KeyslotRoles = map[string]KeyslotRoleInfo{
		// TODO:FDEM: use a constant
		"run": {
			PrimaryKeyID: 0,
		},
		// TODO:FDEM: use a constant
		"run+recover": {
			PrimaryKeyID: 0,
		},
		// TODO:FDEM: use a constant
		"recover": {
			PrimaryKeyID: 0,
		},
	}

	for _, disk := range disks {
		statePrimaryKey, hasStatePrimaryKey := s.PrimaryKeys[0]
		if !hasStatePrimaryKey {
			digest, err := getPrimaryKeyDigest(disk.DevPath())
			if err != nil {
				if !errors.Is(err, secboot.ErrKernelKeyNotFound) {
					return fmt.Errorf("cannot obtain primary key digest for data device %s: %w", disk.DevPath(), err)
				}
				logger.Noticef("cannot obtain primary key digest for data device %s: %v", disk.DevPath(), err)
			} else {
				s.PrimaryKeys[0] = PrimaryKeyInfo{Digest: digest}
			}
		} else {
			sameDigest, err := statePrimaryKey.Digest.verifyPrimaryKeyDigest(disk.DevPath())
			if err != nil {
				if !errors.Is(err, secboot.ErrKernelKeyNotFound) {
					return fmt.Errorf("cannot obtain primary key digest for data device %s: %w", disk.DevPath(), err)
				}
				logger.Noticef("cannot obtain primary key digest for data device %s: %v", disk.DevPath(), err)
			} else if !sameDigest {
				return fmt.Errorf("primary key for data and save partition are not the same")
			}
		}

		legacyKeys := disk.LegacyKeys()
		method, err := device.SealedKeysMethod(dirs.GlobalRootDir)
		if err != nil {
			// No need to warn if that did not work. Just debug.
			logger.Debugf("cannot find sealed keys method: %v", err)
		}
		hintExpectFDEHook := err == nil && method == device.SealingMethodFDESetupHook
		for _, keyName := range []string{"default", "default-fallback"} {
			if keyName == "default" && disk.ContainerRole() == "system-save" {
				continue
			}
			legacyKey, _ := legacyKeys[keyName]
			// GetPCRHandle parses the key data to know whether it is TPM and what handle was used.
			// However, some old formats have conflicts between hooks and TPM, so for old keys,
			// we hint what is the best way to parse it.
			handle, err := secbootGetPCRHandle(disk.DevPath(), keyName, legacyKey, hintExpectFDEHook)
			if err != nil {
				return fmt.Errorf("cannot obtain counter handle for %s (default): %w", disk.DevPath(), err)
			}
			var profiles []string
			switch keyName {
			case "default":
				profiles = []string{"run", "run+recover"}
			case "default-fallback":
				profiles = []string{"recover"}
			}
			for _, profile := range profiles {
				role := s.KeyslotRoles[profile]
				if s.KeyslotRoles[profile].TPM2PCRPolicyRevocationCounter == 0 {
					role.TPM2PCRPolicyRevocationCounter = handle
					s.KeyslotRoles[profile] = role
				} else if role.TPM2PCRPolicyRevocationCounter != handle {
					return fmt.Errorf("found multiple revocation count for run keys")
				}
			}
		}
	}

	_, hasStatePrimaryKey := s.PrimaryKeys[0]
	if !hasStatePrimaryKey {
		logger.Noticef("WARNING: no primary key was found")
	}

	st.Set(fdeStateKey, s)

	return nil
}

// UpdateParameters updates the parameters for given keyslot role and
// container role.
func (s *FdeState) UpdateParameters(role string, containerRole string, bootModes []string, models []secboot.ModelForSealing, tpmPCRProfile []byte) error {
	roleInfo, hasRole := s.KeyslotRoles[role]
	if !hasRole {
		return fmt.Errorf("cannot find keyslot role %s", role)
	}

	var convertedModels []*Model
	for _, model := range models {
		convertedModels = append(convertedModels, newModel(model))
	}

	if roleInfo.Parameters == nil {
		roleInfo.Parameters = make(map[string]KeyslotRoleParameters)
	}
	roleInfo.Parameters[containerRole] = KeyslotRoleParameters{
		Models:         convertedModels,
		BootModes:      bootModes,
		TPM2PCRProfile: tpmPCRProfile,
	}

	s.KeyslotRoles[role] = roleInfo

	return nil
}

// UpdatePCRHandle updates the policy revocation counter handler for
// a given keyslot role.
func (s *FdeState) UpdatePCRHandle(role string, pcrHandle uint32) error {
	roleInfo, hasRole := s.KeyslotRoles[role]
	if !hasRole {
		return fmt.Errorf("cannot find keyslot role %s", role)
	}

	roleInfo.TPM2PCRPolicyRevocationCounter = pcrHandle

	s.KeyslotRoles[role] = roleInfo

	return nil
}

func updateParameters(st *state.State, role string, containerRole string, bootModes []string, models []secboot.ModelForSealing, tpmPCRProfile []byte) error {
	var s FdeState
	err := st.Get(fdeStateKey, &s)
	if err != nil {
		return err
	}

	if err := s.UpdateParameters(role, containerRole, bootModes, models, tpmPCRProfile); err != nil {
		return err
	}

	st.Set(fdeStateKey, s)

	return nil
}

func (s *FdeState) getParameters(role string, containerRole string) (roleParams *backend.SealingParameters, err error) {
	info, hasRole := s.KeyslotRoles[role]
	if !hasRole {
		return nil, fmt.Errorf("cannot find keyslot role %s", role)
	}

	if info.Parameters == nil {
		return nil, nil
	}
	parameters, hasContainerRole := info.Parameters[containerRole]
	if !hasContainerRole {
		parameters, hasContainerRole = info.Parameters["all"]
	}
	if !hasContainerRole {
		return nil, nil
	}

	roleParams = &backend.SealingParameters{
		BootModes:     parameters.BootModes,
		TpmPCRProfile: parameters.TPM2PCRProfile,
	}

	for _, model := range parameters.Models {
		roleParams.Models = append(roleParams.Models, model)
	}

	return roleParams, nil
}

func (s *FdeState) getRoleInfo(role string) (roleInfo *backend.RoleInfo, err error) {
	info, hasRole := s.KeyslotRoles[role]
	if !hasRole {
		return nil, fmt.Errorf("cannot find keyslot role %s", role)
	}
	roleInfo = &backend.RoleInfo{
		PrimaryKeyID:                   info.PrimaryKeyID,
		TPM2PCRPolicyRevocationCounter: info.TPM2PCRPolicyRevocationCounter,
	}
	return roleInfo, nil
}

func withFdeState(st *state.State, op func(fdeSt *FdeState) (modified bool, err error)) error {
	var fde FdeState
	if err := st.Get(fdeStateKey, &fde); err != nil {
		return err
	}

	mod, err := op(&fde)
	if err != nil {
		return err
	}

	if mod {
		st.Set(fdeStateKey, &fde)
	}
	return nil
}

// fdeRelevantSnaps returns a list of snaps that are relevant in the context of
// FDE and associated boot policies. Specifically this includes the kernel,
// gadget and base snaps.
func fdeRelevantSnaps(st *state.State) ([]string, error) {
	devCtx, err := snapstate.DeviceCtx(st, nil, nil)
	if err != nil {
		return nil, err
	}

	// these snaps, or either their content is measured during boot
	return []string{devCtx.Gadget(), devCtx.Kernel(), devCtx.Base()}, nil
}

func MockGetPrimaryKeyDigest(f func(devicePath string, alg crypto.Hash) ([]byte, []byte, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking GetPrimaryKeyDigest can be done only from tests")

	old := secbootGetPrimaryKeyDigest
	secbootGetPrimaryKeyDigest = f
	return func() {
		secbootGetPrimaryKeyDigest = old
	}
}

func MockVerifyPrimaryKeyDigest(f func(devicePath string, alg crypto.Hash, salt []byte, digest []byte) (bool, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking VerifyPrimaryKeyDigest can be done only from tests")

	old := secbootVerifyPrimaryKeyDigest
	secbootVerifyPrimaryKeyDigest = f
	return func() {
		secbootVerifyPrimaryKeyDigest = old
	}
}

func MockSecbootGetPCRHandle(f func(devicePath, keySlot, keyFile string, hintExpectFDEHook bool) (uint32, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking secboot.GetPCRHandle can be done only from tests")

	old := secbootGetPCRHandle
	secbootGetPCRHandle = f
	return func() {
		secbootGetPCRHandle = old
	}
}

// ExpandSystemContainerRoles expands the given key slot name
// into a list of key slot references for default system
// container roles i.e. [system-data, system-save].
func ExpandSystemContainerRoles(keyslotName string) []KeyslotRef {
	return []KeyslotRef{
		{ContainerRole: "system-data", Name: keyslotName},
		{ContainerRole: "system-save", Name: keyslotName},
	}
}

// KeyslotRef uniquely identifies a target key slot by
// its container role and name.
type KeyslotRef struct {
	Name          string `json:"name"`
	ContainerRole string `json:"container-role"`
}

func (k KeyslotRef) String() string {
	return fmt.Sprintf("(container-role: %q, name: %q)", k.ContainerRole, k.Name)
}

// Validate that the key slot reference points to expected key slots.
func (k KeyslotRef) Validate(keyslotType KeyslotType) error {
	if len(k.ContainerRole) == 0 {
		return errors.New("container role cannot be empty")
	}
	if len(k.Name) == 0 {
		return errors.New("name cannot be empty")
	}
	// This constraint could be relaxed later when snapd supports user containers.
	if k.ContainerRole != "system-data" && k.ContainerRole != "system-save" {
		return fmt.Errorf(`unsupported container role %q, expected "system-data" or "system-save"`, k.ContainerRole)
	}

	isSystemKeyslot := false
	switch keyslotType {
	case KeyslotTypeRecovery:
		isSystemKeyslot = k.Name == "default-recovery"
	case KeyslotTypePlatform:
		isSystemKeyslot = k.Name == "default" || k.Name == "default-fallback"
	default:
		return fmt.Errorf("internal error: unexpected key slot type %q", keyslotType)
	}

	if !isSystemKeyslot {
		// External key slots cannot use reserved prefixes.
		reservedPrefixes := []string{"snap", "default"}
		for _, prefix := range reservedPrefixes {
			if strings.HasPrefix(k.Name, prefix) {
				return fmt.Errorf("only system key slot names can start with %q", prefix)
			}
		}
	}

	return nil
}

func checkRecoveryKeyIDExists(fdemgr *FDEManager, recoveryKeyID string) error {
	var rkeyInfo RecoveryKeyInfo
	err := fdemgr.secretState.Get(recoveryKeyID, &rkeyInfo)
	if err != nil {
		if errors.Is(err, backend.ErrNoSecret) {
			// This might mean that the recovery key id is not valid or system
			// rebooted and the associated recovery key was lost from the cache.
			return &InvalidRecoveryKeyError{Reason: InvalidRecoveryKeyReasonNotFound}
		}
		return err
	}
	if rkeyInfo.Expired(time.Now()) {
		return &InvalidRecoveryKeyError{Reason: InvalidRecoveryKeyReasonExpired}
	}
	return nil
}

// LUKS header key slot limit is 32 so the theoretical maximum limit is
// 16 key slots to allow for reprovisioning (and tmp key slots) which
// could duplicate all existing keys.
//
// Practically, we should impose a more strict artificial limit that can be
// relaxed later since the use cases for extra keys are currently fairly
// limited anyway.
const maxContainerCapacity = 8

func checkSufficientContainerCapacity(fdemgr *FDEManager, keyslotRefs []KeyslotRef) error {
	if len(keyslotRefs) == 0 {
		// Nothing to do.
		return nil
	}

	need := make(map[string]int)
	for _, ref := range keyslotRefs {
		need[ref.ContainerRole]++
	}

	containers, err := fdemgr.GetEncryptedContainers()
	if err != nil {
		return err
	}

	have := make(map[string]int, len(need))
	for _, container := range containers {
		// TODO:FDEM: Refactor this into a helper on EncryptedContainer
		// that can be also used in GetKeyslots.
		recoveryKeys, err := secbootListContainerRecoveryKeyNames(container.DevPath())
		if err != nil {
			return fmt.Errorf("cannot obtain recovery keys for %q: %v", container.DevPath(), err)
		}
		platformKeys, err := secbootListContainerUnlockKeyNames(container.DevPath())
		if err != nil {
			return fmt.Errorf("cannot obtain platform keys for %q: %v", container.DevPath(), err)
		}
		have[container.ContainerRole()] = len(recoveryKeys) + len(platformKeys)
	}

	var containersWithInsufficientCapacity []string
	for containerRole, needed := range need {
		if have[containerRole]+needed > maxContainerCapacity {
			containersWithInsufficientCapacity = append(containersWithInsufficientCapacity, containerRole)
		}
	}
	if len(containersWithInsufficientCapacity) != 0 {
		sort.Strings(containersWithInsufficientCapacity)
		return &InsufficientContainerCapacityError{ContainerRoles: containersWithInsufficientCapacity}
	}

	return nil
}

// AddRecoveryKey creates a taskset that adds a recovery key for
// the specified target key slots using the recovery key identified
// by recoveryKeyID.
//
// If the recovery key ID is invalid, an InvalidRecoveryKeyError is returned.
//
// If any key slot from keyslotRefs already exists, a KeyslotsAlreadyExistsError is returned.
//
// If some target container has insufficient capacity, an InsufficientContainerCapacity is returned.
func AddRecoveryKey(st *state.State, recoveryKeyID string, keyslotRefs []KeyslotRef) (*state.TaskSet, error) {
	if len(keyslotRefs) == 0 {
		return nil, fmt.Errorf("keyslots cannot be empty")
	}

	for _, keyslotRef := range keyslotRefs {
		if err := keyslotRef.Validate(KeyslotTypeRecovery); err != nil {
			return nil, fmt.Errorf("invalid key slot reference %s: %v", keyslotRef.String(), err)
		}
	}

	// Note: Checking that there are no ongoing conflicting changes and that the
	// targeted key slots do not exist while state is locked ensures that we don't
	// suffer from TOCTOU.

	if err := CheckFDEChangeConflict(st); err != nil {
		return nil, err
	}

	fdemgr := fdeMgr(st)

	if err := checkRecoveryKeyIDExists(fdemgr, recoveryKeyID); err != nil {
		// Don't wrap to expose InvalidRecoveryKeyError to the caller.
		return nil, err
	}

	if err := checkSufficientContainerCapacity(fdemgr, keyslotRefs); err != nil {
		return nil, err
	}

	currentKeyslots, _, err := fdemgr.GetKeyslots(keyslotRefs)
	if err != nil {
		return nil, err
	}
	if len(currentKeyslots) != 0 {
		return nil, &KeyslotsAlreadyExistsError{Keyslots: currentKeyslots}
	}

	ts := state.NewTaskSet()

	addRecoveryKeys := st.NewTask("fde-add-recovery-keys", "Add recovery key slots")
	addRecoveryKeys.Set("recovery-key-id", recoveryKeyID)
	addRecoveryKeys.Set("keyslots", keyslotRefs)
	ts.AddTask(addRecoveryKeys)

	return ts, nil
}

const tmpKeyslotPrefix = "snapd-tmp"

// ReplaceRecoveryKey creates a taskset that replaces the
// recovery key for the specified target key slots using
// the recovery key identified by recoveryKeyID.
//
// If keyslotRefs is empty, the "default-recovery" key slot is
// used by default for both the "system-data" and "system-save"
// container roles.
//
// If the recovery key ID is invalid, an InvalidRecoveryKeyError is returned.
//
// If any key slot from keyslotRefs does not exist, a KeyslotRefsNotFoundError is returned.
func ReplaceRecoveryKey(st *state.State, recoveryKeyID string, keyslotRefs []KeyslotRef) (*state.TaskSet, error) {
	if len(keyslotRefs) == 0 {
		// target default-recovery key slots by default if no key slot targets are specified
		keyslotRefs = append(keyslotRefs,
			KeyslotRef{ContainerRole: "system-data", Name: "default-recovery"},
			KeyslotRef{ContainerRole: "system-save", Name: "default-recovery"},
		)
	}

	for _, keyslotRef := range keyslotRefs {
		if err := keyslotRef.Validate(KeyslotTypeRecovery); err != nil {
			return nil, fmt.Errorf("invalid key slot reference %s: %v", keyslotRef.String(), err)
		}
	}

	// Note: Checking that there are no ongoing conflicting changes and that the
	// targeted key slots exist while state is locked ensures that we don't suffer
	// from TOCTOU.

	if err := CheckFDEChangeConflict(st); err != nil {
		return nil, err
	}

	fdemgr := fdeMgr(st)

	if err := checkRecoveryKeyIDExists(fdemgr, recoveryKeyID); err != nil {
		// don't wrap to expose InvalidRecoveryKeyError to the caller.
		return nil, err
	}

	currentKeyslots, missing, err := fdemgr.GetKeyslots(keyslotRefs)
	if err != nil {
		return nil, err
	}
	if len(missing) != 0 {
		return nil, &KeyslotRefsNotFoundError{KeyslotRefs: missing}
	}

	tmpKeyslotRefs := make([]KeyslotRef, 0, len(keyslotRefs))
	tmpKeyslotRenames := make(map[string]string, len(keyslotRefs))
	for _, keyslot := range currentKeyslots {
		if keyslot.Type != KeyslotTypeRecovery {
			return nil, fmt.Errorf("invalid key slot reference %s: unsupported type %q, expected %q", keyslot.Ref().String(), keyslot.Type, KeyslotTypeRecovery)
		}

		tmpKeyslotRef, err := fdemgr.NextUniqueKeyslot(keyslot.ContainerRole, tmpKeyslotPrefix)
		if err != nil {
			return nil, err
		}

		tmpKeyslotRefs = append(tmpKeyslotRefs, tmpKeyslotRef)
		tmpKeyslotRenames[tmpKeyslotRef.String()] = keyslot.Name
	}

	ts := state.NewTaskSet()

	addTemporaryRecoveryKeys := st.NewTask("fde-add-recovery-keys", "Add temporary recovery key slots")
	addTemporaryRecoveryKeys.Set("recovery-key-id", recoveryKeyID)
	addTemporaryRecoveryKeys.Set("keyslots", tmpKeyslotRefs)
	// Force remove all tmp keyslots during cleanup in case of erroring
	// after a re-run (e.g. after system or snapd restart) where we might
	// have lost the credentials (e.g. passphrase) stored in-memory after
	// system reboot.
	//
	// Note that it is fine to remove all added keys because the original
	// keyslots being replaced are only removed after the tmp keys have
	// been successfully added.
	addTemporaryRecoveryKeys.Set("remove-all-on-error", true)
	ts.AddTask(addTemporaryRecoveryKeys)

	removeOldRecoveryKeys := st.NewTask("fde-remove-keys", "Remove old recovery key slots")
	removeOldRecoveryKeys.Set("keyslots", keyslotRefs)
	removeOldRecoveryKeys.WaitFor(addTemporaryRecoveryKeys)
	ts.AddTask(removeOldRecoveryKeys)

	renameTemporaryRecoveryKeys := st.NewTask("fde-rename-keys", "Rename temporary recovery key slots")
	renameTemporaryRecoveryKeys.Set("keyslots", tmpKeyslotRefs)
	renameTemporaryRecoveryKeys.Set("renames", tmpKeyslotRenames)
	renameTemporaryRecoveryKeys.WaitFor(removeOldRecoveryKeys)
	ts.AddTask(renameTemporaryRecoveryKeys)

	return ts, nil
}

type expiringChangeAuthOptions struct {
	expiringSecretMixin

	Old string `json:"old"`
	New string `json:"new"`
}

// ChangeAuth creates a taskset that changes the PIN or
// passphrase for the specified target key slots.
//
// If keyslotRefs is empty, the following key slots are targets:
//   - container-role: system-data, name: default
//   - container-role: system-data, name: default-fallback
//   - container-role: system-save, name: default-fallback
func ChangeAuth(st *state.State, authMode device.AuthMode, old, new string, keyslotRefs []KeyslotRef) (*state.TaskSet, error) {
	switch authMode {
	case device.AuthModePassphrase:
		// Do nothing, accept all passphrases.
	case device.AuthModePIN:
		// Validate PIN format.
		if err := device.ValidatePIN(old); err != nil {
			return nil, err
		}
		if err := device.ValidatePIN(new); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("internal error: unexpected authentication mode %q", authMode)
	}

	if len(keyslotRefs) == 0 {
		// By default, target keys that would have been PIN/passphrase protected during installation.
		keyslotRefs = append(keyslotRefs,
			KeyslotRef{ContainerRole: "system-data", Name: "default"},
			KeyslotRef{ContainerRole: "system-data", Name: "default-fallback"},
			KeyslotRef{ContainerRole: "system-save", Name: "default-fallback"},
		)
	}

	for _, keyslotRef := range keyslotRefs {
		if err := keyslotRef.Validate(KeyslotTypePlatform); err != nil {
			return nil, fmt.Errorf("invalid key slot reference %s: %v", keyslotRef.String(), err)
		}
	}

	// Note: Checking that there are no ongoing conflicting changes and that the
	// targeted key slots exist while state is locked ensures that we don't suffer
	// from TOCTOU.

	if err := CheckFDEChangeConflict(st); err != nil {
		return nil, err
	}

	mgr := fdeMgr(st)

	keyslots, missing, err := mgr.GetKeyslots(keyslotRefs)
	if err != nil {
		return nil, err
	}

	if len(missing) != 0 {
		return nil, &KeyslotRefsNotFoundError{KeyslotRefs: missing}
	}

	for _, keyslot := range keyslots {
		if keyslot.Type != KeyslotTypePlatform {
			return nil, fmt.Errorf("invalid key slot reference %s: unsupported type %q, expected %q", keyslot.Ref().String(), keyslot.Type, KeyslotTypePlatform)
		}
		kd, err := keyslot.KeyData()
		if err != nil {
			return nil, fmt.Errorf("cannot read key data for %s: %v", keyslot.Ref().String(), err)
		}
		if kd.AuthMode() != authMode {
			return nil, fmt.Errorf("invalid key slot reference %s: unsupported authentication mode %q, expected %q", keyslot.Ref().String(), kd.AuthMode(), authMode)
		}
	}

	// Consume a rate-limit token as the final gate before the credentials are
	// trialed against the sealed key. This mirrors the TPM DA lockout counter
	// and ensures snapd never lets enough attempts through to trip actual
	// hardware DA lockout. This is intentionally response-agnostic: every
	// attempt consumes a token regardless of the eventual trial result, the
	// fde-change-auth task handler is responsible for reclaiming the consumed
	// token on success.
	if err := consumeDALockoutToken(st); err != nil {
		return nil, err
	}

	// Auth data must be in memory to avoid leaking credentials.
	changeAuthID, err := mgr.newChangeAuthID()
	if err != nil {
		return nil, err
	}
	opts := &expiringChangeAuthOptions{Old: old, New: new}
	opts.Expiration = timeNow().Add(secretExpireAfter)
	if err := mgr.secretState.Set(changeAuthID, opts); err != nil {
		return nil, fmt.Errorf("cannot store authentication options: %v", err)
	}

	ts := state.NewTaskSet()

	var summary string
	switch authMode {
	case device.AuthModePassphrase:
		summary = "Change passphrase protected key slots"
	case device.AuthModePIN:
		summary = "Change PIN protected key slots"
	}
	changeAuth := st.NewTask("fde-change-auth", summary)
	changeAuth.Set("keyslots", keyslotRefs)
	changeAuth.Set("auth-mode", authMode)
	changeAuth.Set("change-auth-id", changeAuthID)
	ts.AddTask(changeAuth)

	return ts, nil
}

// SystemEncryptedFromState reports whether FDE is enabled on the system.
// It returns true if FDE is enabled, or false otherwise.
func SystemEncryptedFromState(st *state.State) (bool, error) {
	mgr := fdeMgr(st)
	encrypted, err := mgr.systemEncrypted()
	if err != nil {
		return false, fmt.Errorf("cannot determine if system is encrypted: %v", err)
	}
	return encrypted, nil
}

type expiringVolumesAuthOptions struct {
	expiringSecretMixin

	device.VolumesAuthOptions
}

// ReplacePlatformKey creates a taskset that replaces the
// platform protected key for the specified target key slots.
//
// If keyslotRefs is empty, the following key slots are targets:
//   - container-role: system-data, name: default
//   - container-role: system-data, name: default-fallback
//   - container-role: system-save, name: default-fallback
func ReplacePlatformKey(st *state.State, volumesAuth *device.VolumesAuthOptions, keyslotRefs []KeyslotRef) (*state.TaskSet, error) {
	authMode := device.AuthModeNone
	if volumesAuth != nil {
		if err := volumesAuth.Validate(); err != nil {
			return nil, err
		}
		authMode = volumesAuth.Mode
	}

	var keyType string
	switch authMode {
	case device.AuthModePassphrase:
		keyType = "passphrase"
	case device.AuthModePIN:
		keyType = "pin"
	case device.AuthModeNone:
		keyType = "platform"
	default:
		return nil, fmt.Errorf("internal error: unexpected authentication mode %q", authMode)
	}

	if len(keyslotRefs) == 0 {
		// By default, target platform keys that would have been added during installation.
		keyslotRefs = append(keyslotRefs,
			KeyslotRef{ContainerRole: "system-data", Name: "default"},
			KeyslotRef{ContainerRole: "system-data", Name: "default-fallback"},
			KeyslotRef{ContainerRole: "system-save", Name: "default-fallback"},
		)
	}

	for _, keyslotRef := range keyslotRefs {
		if err := keyslotRef.Validate(KeyslotTypePlatform); err != nil {
			return nil, fmt.Errorf("invalid key slot reference %s: %v", keyslotRef.String(), err)
		}
	}

	// Note: Checking that there are no ongoing conflicting changes and that the
	// targeted key slots exist while state is locked ensures that we don't suffer
	// from TOCTOU.

	if err := checkFDEParametersChangeConflicts(st); err != nil {
		return nil, err
	}

	if err := CheckFDEChangeConflict(st); err != nil {
		return nil, err
	}

	mgr := fdeMgr(st)

	keyslots, missing, err := mgr.GetKeyslots(keyslotRefs)
	if err != nil {
		return nil, err
	}

	if len(missing) != 0 {
		return nil, &KeyslotRefsNotFoundError{KeyslotRefs: missing}
	}

	tmpKeyslotRefs := make([]KeyslotRef, 0, len(keyslotRefs))
	tmpKeyslotRenames := make(map[string]string, len(keyslotRefs))
	tmpKeyslotRoles := make(map[string][]string, len(keyslots))
	for _, keyslot := range keyslots {
		if keyslot.Type != KeyslotTypePlatform {
			return nil, fmt.Errorf("invalid key slot reference %s: unsupported type %q, expected %q", keyslot.Ref().String(), keyslot.Type, KeyslotTypePlatform)
		}
		kd, err := keyslot.KeyData()
		if err != nil {
			return nil, fmt.Errorf("cannot read key data for %s: %v", keyslot.Ref().String(), err)
		}

		// TODO:FDEM: support FDE hook setup
		if kd.PlatformName() != secboot.PlatformTpm2 {
			return nil, fmt.Errorf("invalid key slot reference %s: unsupported platform %q, expected %q", keyslot.Ref().String(), kd.PlatformName(), secboot.PlatformTpm2)
		}

		tmpKeyslotRef, err := mgr.NextUniqueKeyslot(keyslot.ContainerRole, tmpKeyslotPrefix)
		if err != nil {
			return nil, err
		}

		tmpKeyslotRefs = append(tmpKeyslotRefs, tmpKeyslotRef)
		tmpKeyslotRenames[tmpKeyslotRef.String()] = keyslot.Name
		tmpKeyslotRoles[tmpKeyslotRef.String()] = kd.Roles()
	}

	ts := state.NewTaskSet()

	addTemporaryKeys := st.NewTask("fde-add-platform-keys", fmt.Sprintf("Add temporary %s key slots", keyType))
	addTemporaryKeys.Set("keyslots", tmpKeyslotRefs)
	addTemporaryKeys.Set("auth-mode", authMode)
	addTemporaryKeys.Set("roles", tmpKeyslotRoles)
	if volumesAuth != nil {
		// Auth data must be in memory to avoid leaking credentials.
		volumesAuthID, err := mgr.newVolumesAuthID()
		if err != nil {
			return nil, err
		}
		opts := &expiringVolumesAuthOptions{VolumesAuthOptions: *volumesAuth}
		opts.Expiration = timeNow().Add(secretExpireAfter)
		if err := mgr.secretState.Set(volumesAuthID, opts); err != nil {
			return nil, fmt.Errorf("cannot store authentication options: %v", err)
		}
		addTemporaryKeys.Set("volumes-auth-id", volumesAuthID)
	}
	// Force remove all tmp keyslots during cleanup in case of erroring
	// after a re-run (e.g. after system or snapd restart) where we might
	// have lost the credentials (e.g. passphrase) stored in-memory after
	// system reboot.
	//
	// Note that it is fine to remove all added keys because the original
	// keyslots being replaced are only removed after the tmp keys have
	// been successfully added.
	addTemporaryKeys.Set("remove-all-on-error", true)
	ts.AddTask(addTemporaryKeys)

	removeOldKeys := st.NewTask("fde-remove-keys", fmt.Sprintf("Remove old %s key slots", keyType))
	removeOldKeys.Set("keyslots", keyslotRefs)
	removeOldKeys.WaitFor(addTemporaryKeys)
	ts.AddTask(removeOldKeys)

	renameTemporaryKeys := st.NewTask("fde-rename-keys", fmt.Sprintf("Rename temporary %s key slots", keyType))
	renameTemporaryKeys.Set("keyslots", tmpKeyslotRefs)
	renameTemporaryKeys.Set("renames", tmpKeyslotRenames)
	renameTemporaryKeys.WaitFor(removeOldKeys)
	ts.AddTask(renameTemporaryKeys)

	return ts, nil
}
