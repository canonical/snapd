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

// Package fdestate implements the manager and state responsible for
// managing full disk encryption keys.
package fdestate

import (
	"crypto"
	"crypto/hmac"
	"errors"
	"fmt"
	"time"

	"github.com/snapcore/snapd/boot"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/gadget/device"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/osutil/disks"
	"github.com/snapcore/snapd/overlord/fdestate/backend"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/randutil"
	"github.com/snapcore/snapd/secboot"
	"github.com/snapcore/snapd/secboot/keys"
	"github.com/snapcore/snapd/snapdenv"
	"github.com/snapcore/snapd/strutil"
)

var (
	backendResealKeyForBootChains        = backend.ResealKeyForBootChains
	randutilRandomString                 = randutil.RandomString
	disksDMCryptUUIDFromMountPoint       = disks.DMCryptUUIDFromMountPoint
	bootHostUbuntuDataForMode            = boot.HostUbuntuDataForMode
	keysNewRecoveryKey                   = keys.NewRecoveryKey
	timeNow                              = time.Now
	secbootCheckRecoveryKey              = secboot.CheckRecoveryKey
	secbootReadContainerKeyData          = secboot.ReadContainerKeyData
	secbootListContainerRecoveryKeyNames = secboot.ListContainerRecoveryKeyNames
	secbootListContainerUnlockKeyNames   = secboot.ListContainerUnlockKeyNames
)

func init() {
	// TODO:FDEM: Enforce that tasks are registered to be allowed to do resealing.
	// This could be achieved by some token mechanism that is passed from the task
	// down the call stack to the bottom-most reseal method that can only be acquired
	// by registering the task as a resealing task similar to swfeats.RegisterChangeKind.
	snapstate.RegisterResealingTaskKind("efi-secureboot-db-update-prepare")
	snapstate.RegisterResealingTaskKind("efi-secureboot-db-update")
	snapstate.RegisterResealingTaskKind("fde-add-platform-keys")
}

var ErrNotInitialized = errors.New("fde state was not initialized")

// FDEManager is responsible for managing full disk encryption keys.
type FDEManager struct {
	state   *state.State
	initErr error

	preseed bool
	mode    string

	secretState backend.SecretState
}

type fdeMgrKey struct{}

func initModeFromModeenv(m *FDEManager) error {
	mode, explicit, err := boot.SystemMode("")
	if err != nil {
		return err
	}

	if explicit {
		// FDE manager is only relevant on systems where mode set explicitly,
		// that is UC20
		m.mode = mode
	}
	return nil
}

func Manager(st *state.State, runner *state.TaskRunner) (*FDEManager, error) {
	m := &FDEManager{
		state:   st,
		preseed: snapdenv.Preseeding(),
		initErr: ErrNotInitialized,
	}

	boot.ResealKeyForBootChains = m.resealKeyForBootChains

	if !secboot.WithSecbootSupport {
		m.initErr = fmt.Errorf("FDE manager is not operational in builds without secboot support")
	} else if m.preseed {
		// nothing to do in preseeding mode, but set the init error so that
		// attempts to use fdemgr will fail
		m.initErr = fmt.Errorf("internal error: FDE manager cannot be used in preseeding mode")
	} else {
		if err := initModeFromModeenv(m); err != nil {
			return nil, err
		}
	}

	st.Lock()
	defer st.Unlock()

	m.secretState = backend.NewSecretState(m)

	st.Cache(fdeMgrKey{}, m)

	snapstate.RegisterAffectedSnapsByKind("efi-secureboot-db-update", dbxUpdateAffectedSnaps)
	// this will block essential snaps from being refreshed with a conflict error
	// which is strange from a UX perspective but it is necessary to prevent
	// conflicting reseal/seal operations from racing when reading/writing
	// FDE state parameters.
	snapstate.RegisterAffectedSnapsByKind("fde-add-platform-keys", addPlatformKeysAffectedSnaps)

	runner.AddHandler("efi-secureboot-db-update-prepare",
		m.doEFISecurebootDBUpdatePrepare, m.undoEFISecurebootDBUpdatePrepare)
	runner.AddCleanup("efi-secureboot-db-update-prepare", m.doEFISecurebootDBUpdatePrepareCleanup)
	runner.AddHandler("efi-secureboot-db-update", m.doEFISecurebootDBUpdate, nil)
	runner.AddBlocked(func(t *state.Task, running []*state.Task) bool {
		switch t.Kind() {
		case "efi-secureboot-db-update":
			return isEFISecurebootDBUpdateBlocked(t)
		}

		return false
	})

	runner.AddHandler("fde-add-recovery-keys", m.doAddRecoveryKeys, nil)
	runner.AddHandler("fde-remove-keys", m.doRemoveKeys, nil)
	runner.AddHandler("fde-rename-keys", m.doRenameKeys, nil)
	runner.AddHandler("fde-change-auth", m.doChangeAuth, nil)
	runner.AddHandler("fde-add-platform-keys", m.doAddPlatformKeys, nil)
	runner.AddBlocked(func(t *state.Task, running []*state.Task) bool {
		if isFDETask(t) {
			for _, tRunning := range running {
				if isFDETask(tRunning) {
					// prevent two fde operations affecting keyslots from
					// running in parallel
					return true
				}
			}
		}
		return false
	})

	runner.AddHandler("check-reseal", m.doCheckReseal, nil)

	return m, nil
}

// Ensure implements StateManager.Ensure
func (m *FDEManager) Ensure() error {
	return nil
}

// Stop releases the resources associated with the secret state.
func (m *FDEManager) Stop() {
	m.state.Lock()
	defer m.state.Unlock()

	if m.secretState != nil {
		if err := m.secretState.Close(); err != nil {
			logger.Noticef("cannot close secret state: %v", err)
		}
	}
}

// StartUp implements StateStarterUp.StartUp.
func (m *FDEManager) StartUp() error {
	if m.initErr != ErrNotInitialized {
		return nil
	}

	m.state.Lock()
	defer m.state.Unlock()

	if snapstate.EarlyDeviceStartup != nil {
		// DeviceManager.StartUp will report the cached error later in the startup
		// sequence. Avoid reporting the same error from both managers.
		if err := snapstate.EarlyDeviceStartup(m.state); err != nil {
			m.setInitError(fmt.Errorf("cannot perform early device startup: %v", err))
			return nil
		}
	}

	err := func() error {
		if m.mode == "run" {
			// TODO:FDEM: should we try to initialize the state in
			// install/recover/factory-reset modes?
			if err := initializeState(m.state); err != nil {
				return fmt.Errorf("cannot initialize FDE state: %v", err)
			}
		}
		return nil
	}()
	m.setInitError(err)
	return nil
}

func (m *FDEManager) setInitError(err error) {
	if err != nil {
		logger.Noticef("cannot complete FDE state manager startup: %v", err)
	}
	m.initErr = err
}

func (m *FDEManager) isFunctional() error {
	// TODO:FDEM: use more specific errors to capture different error states
	return m.initErr
}

// ReloadModeenv is a helper function for forcing a reload of modeenv. Only
// useful in integration testing.
func (m *FDEManager) ReloadModeenv() error {
	osutil.MustBeTestBinary("ReloadModeenv can only be called from tests")
	return initModeFromModeenv(m)
}

func (m *FDEManager) Reinitialize() {
	osutil.MustBeTestBinary("Reinitialize can only be called from tests")
	m.initErr = ErrNotInitialized
	// StartUp never returns an error, it records it in initErr instead.
	m.StartUp()
}

func (m *FDEManager) EnsureLocked() {
	m.state.Cache(struct{}{}, nil) // ensure the state lock is held, panic if not
}

type unlockedStateManager struct {
	*FDEManager
	unlocker boot.Unlocker
}

func (m *unlockedStateManager) Update(role string, containerRole string, parameters *backend.SealingParameters) error {
	return m.UpdateParameters(role, containerRole, parameters.BootModes, parameters.Models, parameters.TpmPCRProfile)
}

func (m *unlockedStateManager) Get(role string, containerRole string) (parameters *backend.SealingParameters, err error) {
	return m.GetParameters(role, containerRole)
}

func (m *unlockedStateManager) RoleInfo(role string) (roleInfo *backend.RoleInfo, err error) {
	return m.GetRoleInfo(role)
}

// VerifyPrimaryKeyAgainstState takes a primary key ID and verifies the
// digest associated to that primary key ID in the state matches the
// given primary key
func (m *FDEManager) VerifyPrimaryKeyAgainstState(primaryKeyID int, primaryKey []byte) bool {
	var s FdeState
	if err := m.state.Get(fdeStateKey, &s); err != nil {
		return false
	}

	primaryKeyInfo, hasID := s.PrimaryKeys[primaryKeyID]
	if !hasID {
		return false
	}

	h := hmac.New(crypto.Hash(primaryKeyInfo.Digest.Algorithm).New, primaryKeyInfo.Digest.Salt[:])
	h.Write(primaryKey)
	return hmac.Equal(h.Sum(nil), primaryKeyInfo.Digest.Digest)
}

func (m *unlockedStateManager) Unlock() (relock func()) {
	if m.unlocker != nil {
		return m.unlocker()
	}
	return func() {}
}

type encryptedContainer struct {
	uuid          string
	containerRole string
	legacyKeys    map[string]string
}

func (disk *encryptedContainer) ContainerRole() string {
	return disk.containerRole
}

func (disk *encryptedContainer) LegacyKeys() map[string]string {
	return disk.legacyKeys
}

func (disk *encryptedContainer) DevPath() string {
	return fmt.Sprintf("/dev/disk/by-uuid/%s", disk.uuid)
}

// GetEncryptedContainers returns the encrypted disks with their keys for
// the current device.
// The list of encrypted disks has no specific order.
func (m *FDEManager) GetEncryptedContainers() ([]backend.EncryptedContainer, error) {
	return GetEncryptedContainers(m.state)
}

// GetEncryptedContainers returns the encrypted disks with their keys for
// the current device.
// The list of encrypted disks has no specific order.
func GetEncryptedContainers(state *state.State) ([]backend.EncryptedContainer, error) {
	deviceCtx, err := snapstate.DeviceCtx(state, nil, nil)
	if err != nil {
		return nil, err
	}
	return getEncryptedContainers(state, deviceCtx)
}

func getEncryptedContainers(state *state.State, deviceCtx snapstate.DeviceContext) ([]backend.EncryptedContainer, error) {
	var foundDisks []backend.EncryptedContainer

	model := deviceCtx.Model()

	dataMountPoints, err := bootHostUbuntuDataForMode(deviceCtx.SystemMode(), model)
	if err != nil {
		logger.Noticef("cannot determine the data mount in this mode: %v", err)
	}
	if err == nil && len(dataMountPoints) != 0 {
		uuid, err := disksDMCryptUUIDFromMountPoint(dataMountPoints[0])
		if err != nil {
			if !errors.Is(err, disks.ErrNoDmUUID) {
				return nil, fmt.Errorf("cannot find UUID for mount %s: %v", dataMountPoints[0], err)
			}
		} else {
			legacyKeys := make(map[string]string)
			defaultPath := device.DataSealedKeyUnder(boot.InitramfsBootEncryptionKeyDir)
			if osutil.FileExists(defaultPath) {
				legacyKeys["default"] = defaultPath
			}
			defaultFallbackPath := device.FallbackDataSealedKeyUnder(boot.InitramfsSeedEncryptionKeyDir)
			if osutil.FileExists(defaultFallbackPath) {
				legacyKeys["default-fallback"] = defaultFallbackPath
			}

			foundDisks = append(foundDisks, &encryptedContainer{uuid: uuid, containerRole: "system-data", legacyKeys: legacyKeys})
		}
	}

	uuid, err := disksDMCryptUUIDFromMountPoint(dirs.SnapSaveDir)

	if err != nil {
		if !errors.Is(err, disks.ErrNoDmUUID) {
			return nil, fmt.Errorf("cannot find UUID for mount %s: %v", dirs.SnapSaveDir, err)
		}
	} else {
		legacyKeys := make(map[string]string)
		defaultFactoryResetFallbackPath := device.FactoryResetFallbackSaveSealedKeyUnder(boot.InitramfsSeedEncryptionKeyDir)
		defaultFallbackPath := device.FallbackSaveSealedKeyUnder(boot.InitramfsSeedEncryptionKeyDir)
		if osutil.FileExists(defaultFactoryResetFallbackPath) {
			legacyKeys["default-fallback"] = defaultFactoryResetFallbackPath
		} else if osutil.FileExists(defaultFallbackPath) {
			legacyKeys["default-fallback"] = defaultFallbackPath
		}
		foundDisks = append(foundDisks, &encryptedContainer{uuid: uuid, containerRole: "system-save", legacyKeys: legacyKeys})
	}

	for i := 0; i < len(foundDisks); i++ {
		for j := i + 1; j < len(foundDisks); j++ {
			// given how the list of found disks is built, this should never happen.
			//
			// it is still important to issue a warning if this ever happens
			// since most key slot operations under assume that the mapping
			// from container-role to volume is unique.
			if foundDisks[i].ContainerRole() == foundDisks[j].ContainerRole() {
				msg := fmt.Sprintf("unexpected system state detected, container roles for disk volumes should map to one volume only: container role %q maps to %s and %s", foundDisks[i].ContainerRole(), foundDisks[i].DevPath(), foundDisks[j].DevPath())
				state.Warnf(msg)
				logger.Noticef(msg)
			}
		}
	}

	return foundDisks, nil
}

type KeyslotType string

const (
	KeyslotTypeRecovery KeyslotType = "recovery"
	KeyslotTypePlatform KeyslotType = "platform"
)

// Keyslot represents a key associated with an encrypted container.
type Keyslot struct {
	// The unique key slot name on the corresponding encrypted container.
	Name string
	// This indicates whether this is a recovery or platform protected key.
	Type KeyslotType
	// This indicates the container role of the corresponding encrypted container.
	ContainerRole string

	devPath string
	keyData secboot.KeyData
}

// Ref returns the corresponding key slot reference.
func (k *Keyslot) Ref() KeyslotRef {
	return KeyslotRef{ContainerRole: k.ContainerRole, Name: k.Name}
}

// KeyData returns secboot.KeyData corresponding to the keyslot.
// This can only be called for KeyslotTypePlatform.
//
// Note: KeyData is lazy loaded once then reused in subsequent calls.
func (k *Keyslot) KeyData() (secboot.KeyData, error) {
	if k.keyData != nil {
		return k.keyData, nil
	}

	if k.Type != KeyslotTypePlatform {
		return nil, fmt.Errorf("internal error: Keyslot.KeyData() is only available for KeyslotTypePlatform, found %q", k.Type)
	}

	keyData, err := secbootReadContainerKeyData(k.devPath, k.Name)
	if err != nil {
		return nil, fmt.Errorf("cannot read key data for %q from %q: %v", k.Name, k.devPath, err)
	}
	k.keyData = keyData
	return keyData, nil
}

// GetKeyslots returns the key slots for the specified key slot references.
// If keyslotRefs is empty, all key slots on all encrypted containers will
// be returned.
func (m *FDEManager) GetKeyslots(keyslotRefs []KeyslotRef) (keyslots []Keyslot, missingRefs []KeyslotRef, err error) {
	allKeyslots := len(keyslotRefs) == 0

	targetKeyslotNamesByContainerRole := make(map[string][]string)
	for _, keyslotRef := range keyslotRefs {
		targetKeyslotNamesByContainerRole[keyslotRef.ContainerRole] = append(targetKeyslotNamesByContainerRole[keyslotRef.ContainerRole], keyslotRef.Name)
	}

	containers, err := m.GetEncryptedContainers()
	if err != nil {
		return nil, nil, err
	}

	keyslots = make([]Keyslot, 0, len(keyslotRefs))
	missingRefs = make([]KeyslotRef, 0)
	for _, container := range containers {
		targetKeyslotNames := targetKeyslotNamesByContainerRole[container.ContainerRole()]
		if !allKeyslots && len(targetKeyslotNames) == 0 {
			continue
		}

		var matchedContainerKeyslots []Keyslot

		// collect recovery key slots
		recoveryKeyNames, err := secbootListContainerRecoveryKeyNames(container.DevPath())
		if err != nil {
			return nil, nil, fmt.Errorf("cannot obtain recovery keys for %q: %v", container.DevPath(), err)
		}
		for _, recoveryKeyName := range recoveryKeyNames {
			if allKeyslots || strutil.ListContains(targetKeyslotNames, recoveryKeyName) {
				matchedContainerKeyslots = append(matchedContainerKeyslots, Keyslot{
					Name:          recoveryKeyName,
					Type:          KeyslotTypeRecovery,
					ContainerRole: container.ContainerRole(),
					devPath:       container.DevPath(),
				})
			}
		}

		// collect platform key slots
		platformKeyNames, err := secbootListContainerUnlockKeyNames(container.DevPath())
		if err != nil {
			return nil, nil, fmt.Errorf("cannot obtain platform keys for %q: %v", container.DevPath(), err)
		}
		for _, platformKeyName := range platformKeyNames {
			if allKeyslots || strutil.ListContains(targetKeyslotNames, platformKeyName) {
				matchedContainerKeyslots = append(matchedContainerKeyslots, Keyslot{
					Name:          platformKeyName,
					Type:          KeyslotTypePlatform,
					ContainerRole: container.ContainerRole(),
					devPath:       container.DevPath(),
				})
			}
		}

		// detect missing key slot references
		for _, targetKeyslotName := range targetKeyslotNames {
			found := false
			for _, keyslot := range matchedContainerKeyslots {
				if keyslot.Name == targetKeyslotName {
					found = true
					break
				}
			}
			if !found {
				missingRefs = append(missingRefs, KeyslotRef{ContainerRole: container.ContainerRole(), Name: targetKeyslotName})
			}
		}

		keyslots = append(keyslots, matchedContainerKeyslots...)
	}

	// XXX: return error if len(keyslots) != keyslotRefs to indicate duplicates?
	return keyslots, missingRefs, nil
}

// GetKeyslots returns the key slots for the specified key slot references.
// If keyslotRefs is empty, all key slots on all encrypted containers will
// be returned.
//
// The state needs to be locked by the caller.
func GetKeyslots(st *state.State, keyslotRefs []KeyslotRef) (keyslots []Keyslot, missingRefs []KeyslotRef, err error) {
	mgr := fdeMgr(st)
	return mgr.GetKeyslots(keyslotRefs)
}

func keyslotsAffectedByTask(t *state.Task) ([]KeyslotRef, error) {
	if !isFDETask(t) {
		return nil, nil
	}

	var keyslots []KeyslotRef
	err := t.Get("keyslots", &keyslots)
	if errors.Is(err, state.ErrNoState) {
		// This is fine, not all FDE tasks should carry the
		// keyslots attribute.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("internal error: cannot obtain keyslots from task %s (%s): %v", t.ID(), t.Summary(), err)
	}

	return keyslots, nil
}

// NextUniqueKeyslot returns a unique keyslot reference given a
// container role and a prefix which  can be used for conflict
// free ephemeral key names. This can be used for temporary
// key names during key replacement or re-provisioning.
// The returned keyslot is only unique within the specified
// container and is formatted as `<prefix>-XX`.
//
// The state needs to be locked by the caller.
func (m *FDEManager) NextUniqueKeyslot(containerRole, prefix string) (ref KeyslotRef, err error) {
	cacheInvalidated := false
	for {
		var reservedKeyslots map[string]bool

		type fdeReservedKeyslotsKey struct{}
		cached := m.state.Cached(fdeReservedKeyslotsKey{})
		if cached == nil {
			// Cache was already empty, no need to invalidate it again
			// below.
			cacheInvalidated = true

			// Mark current keyslots as reserved.
			keyslots, _, err := m.GetKeyslots(nil)
			if err != nil {
				return KeyslotRef{}, fmt.Errorf("internal error: cannot find a unique keyslot for container role %q with prefix %q: %v", containerRole, prefix, err)
			}
			reservedKeyslots = make(map[string]bool, len(keyslots))
			for _, keyslot := range keyslots {
				reservedKeyslots[keyslot.Ref().String()] = true
			}
			// Also, Mark keyslots in non-ready changes as reserved as well.
			for _, chg := range m.state.Changes() {
				if chg.Status().Ready() {
					continue
				}
				for _, t := range chg.Tasks() {
					tKeyslotRefs, err := keyslotsAffectedByTask(t)
					if err != nil {
						return KeyslotRef{}, err
					}
					for _, ref := range tKeyslotRefs {
						reservedKeyslots[ref.String()] = true
					}
				}
			}
		} else {
			reservedKeyslots = cached.(map[string]bool)
		}

		// We should run out of real LUKS2 keyslots ages before we hit this
		// artificial limit. Realistically LUKS2 allows a maximum of 32 keyslots,
		// and since we are aggressively reusing available postfix numbers, all
		// should be good.
		const maxID = 128
		for i := 1; i <= maxID; i++ {
			ref = KeyslotRef{ContainerRole: containerRole, Name: fmt.Sprintf("%s-%d", prefix, i)}
			if !reservedKeyslots[ref.String()] {
				// Mark as reserved even if it is still not used yet to
				// avoid the name being used twice causing a conflict
				// (or worse, incorrect behaviour) later in task
				// handlers.
				reservedKeyslots[ref.String()] = true
				m.state.Cache(fdeReservedKeyslotsKey{}, reservedKeyslots)
				return ref, nil
			}
		}
		// No slots available, try to invalidate the cache and re-populate
		// it from the system and non-ready changes to reuse stale keyslots
		// that were reserved and no longer relevant.
		if cacheInvalidated {
			// Invalidating the cache once is enough.
			break
		}
		m.state.Cache(fdeReservedKeyslotsKey{}, nil)
		cacheInvalidated = true
	}

	return KeyslotRef{}, fmt.Errorf("internal error: cannot find a unique keyslot for container role %q with prefix %q", containerRole, prefix)
}

var _ backend.FDEStateManager = (*unlockedStateManager)(nil)

func (m *FDEManager) resealKeyForBootChains(unlocker boot.Unlocker, method device.SealingMethod, rootdir string, params *boot.ResealKeyForBootChainsParams) error {
	wrapped := &unlockedStateManager{
		FDEManager: m,
		unlocker:   unlocker,
	}
	return backendResealKeyForBootChains(wrapped, method, rootdir, params)
}

func fdeMgr(st *state.State) *FDEManager {
	c := st.Cached(fdeMgrKey{})
	if c == nil {
		panic("internal error: FDE manager is not yet associated with state")
	}
	return c.(*FDEManager)
}

func (m *FDEManager) UpdateParameters(role string, containerRole string, bootModes []string, models []secboot.ModelForSealing, tpmPCRProfile []byte) error {
	return updateParameters(m.state, role, containerRole, bootModes, models, tpmPCRProfile)
}

func (m *FDEManager) GetParameters(role string, containerRole string) (roleParams *backend.SealingParameters, err error) {
	var s FdeState
	err = m.state.Get(fdeStateKey, &s)
	if err != nil {
		return nil, err
	}

	return s.getParameters(role, containerRole)
}

func (m *FDEManager) GetRoleInfo(role string) (roleInfo *backend.RoleInfo, err error) {
	var s FdeState
	err = m.state.Get(fdeStateKey, &s)
	if err != nil {
		return nil, err
	}

	return s.getRoleInfo(role)
}

// ensureParametersLoadedWithMaybeReseal will force a reseal if the
// passed key role and container role do not have their parameters
// loaded in the FDE state.
//
// This is needed because the FDE state is only partially initialized
// until a reseal affecting all key roles occurs. This helper
// effectively does its job once and then is considered a no-op when
// called with a valid key role and container role because it checks
// if the parameters are loaded first before forcing the reseal.
//
// Note: The state will be unlocked/relocked if a reseal is attempted.
func (m *FDEManager) ensureParametersLoadedWithMaybeReseal(role, containerRole string) error {
	roleParams, err := m.GetParameters(role, containerRole)
	if err != nil {
		return err
	}
	if roleParams != nil {
		// nothing to do
		return nil
	}

	method, err := device.SealedKeysMethod(dirs.GlobalRootDir)
	if err != nil {
		return err
	}

	// TODO:FDEM: we don't really need to force a reseal, it should
	// be enough to calculate the parameters. For now, this is okay
	// until we have a better way for loading FDE parameters.

	wrapped := &unlockedStateManager{
		FDEManager: m,
		unlocker:   m.state.Unlocker(),
	}
	return boot.WithBootChains(func(bc boot.BootChains) error {
		params := boot.ResealKeyForBootChainsParams{
			BootChains: bc,
			Options:    boot.ResealKeyToModeenvOptions{Force: true},
		}
		return backendResealKeyForBootChains(wrapped, method, dirs.GlobalRootDir, &params)
	}, method)
}

const secretExpireAfter = 5 * time.Minute

func (m *FDEManager) newSecretID(prefix string) (string, error) {
	const maxRetries = 10
	var retryCnt int
	for {
		if retryCnt >= maxRetries {
			return "", errors.New("internal error: cannot generate secret key: max retries reached")
		}
		secretID := fmt.Sprintf("%s:%s", prefix, randutilRandomString(10))
		// check for secret-id hash collision
		if m.secretState.Has(secretID) {
			// collision detected, retry
			retryCnt++
			continue
		}
		return secretID, nil
	}
}

func (m *FDEManager) newRecoveryKeyID() (string, error) {
	return m.newSecretID("rkey")
}

func (m *FDEManager) newChangeAuthID() (string, error) {
	return m.newSecretID("change-auth")
}

func (m *FDEManager) newVolumesAuthID() (string, error) {
	return m.newSecretID("volumes-auth")
}

type expiringSecretMixin struct {
	// Expiration indicates the expiration date for the secret.
	// If unset, this means that the secret will never expire.
	Expiration time.Time `json:"expiration,omitzero"`
}

func (m *expiringSecretMixin) Expired(currTime time.Time) bool {
	if m.Expiration.IsZero() {
		return false
	}
	return currTime.After(m.Expiration)
}

type RecoveryKeyInfo struct {
	expiringSecretMixin

	Key keys.RecoveryKey `json:"key"`
}

// GenerateRecoveryKey generates a recovery key and its corresponding id
// with an expiration time `secretExpireAfter`.
//
// The state needs to be locked by the caller.
func (m *FDEManager) GenerateRecoveryKey() (rkey keys.RecoveryKey, keyID string, err error) {
	if m.secretState == nil {
		return keys.RecoveryKey{}, "", errors.New("internal error: secretState is nil")
	}

	keyID, err = m.newRecoveryKeyID()
	if err != nil {
		return keys.RecoveryKey{}, "", err
	}

	rkey, err = keysNewRecoveryKey()
	if err != nil {
		return keys.RecoveryKey{}, "", fmt.Errorf("internal error: cannot generate recovery key: %v", err)
	}

	rkeyInfo := &RecoveryKeyInfo{Key: rkey}
	rkeyInfo.Expiration = timeNow().Add(secretExpireAfter)

	if err := m.secretState.Set(keyID, rkeyInfo); err != nil {
		return keys.RecoveryKey{}, "", fmt.Errorf("internal error: cannot store recovery key: %v", err)
	}

	return rkey, keyID, nil
}

// GenerateRecoveryKey generates a recovery key and its corresponding id
// with an expiration time `secretExpireAfter`.
//
// The state needs to be locked by the caller.
func GenerateRecoveryKey(st *state.State) (rkey keys.RecoveryKey, keyID string, err error) {
	mgr := fdeMgr(st)
	return mgr.GenerateRecoveryKey()
}

// GetRecoveryKey retrieves a recovery key by its key-id. The key can only
// be retrieved once and is immediately deleted after being retrieved.
// An error is returned if the corresponding recovery key is expired.
//
// The state needs to be locked by the caller.
func GetRecoveryKey(st *state.State, keyID string) (rkey keys.RecoveryKey, err error) {
	mgr := fdeMgr(st)

	if mgr.secretState == nil {
		return keys.RecoveryKey{}, errors.New("internal error: secretState is nil")
	}

	var rkeyInfo RecoveryKeyInfo
	err = mgr.secretState.Get(keyID, &rkeyInfo)
	if err != nil {
		return keys.RecoveryKey{}, err
	}
	// generated recovery key can only be used once.
	if err := mgr.secretState.Set(keyID, nil); err != nil {
		return keys.RecoveryKey{}, err
	}

	if rkeyInfo.Expired(time.Now()) {
		return keys.RecoveryKey{}, errors.New("recovery key has expired")
	}

	return rkeyInfo.Key, nil
}

// CheckRecoveryKey tests that the specified recovery key unlocks the
// specified container roles. If containerRoles is empty, the recovery
// key will be tested against all container roles. Also, If a container
// role from containerRoles does not exist, an error is returned.
//
// The state must be locked by the caller.
func (m *FDEManager) CheckRecoveryKey(rkey keys.RecoveryKey, containerRoles []string) error {
	containers, err := m.GetEncryptedContainers()
	if err != nil {
		return err
	}

	allContainers := len(containerRoles) == 0
	found := make(map[string]bool, len(containerRoles))
	for _, container := range containers {
		if allContainers || strutil.ListContains(containerRoles, container.ContainerRole()) {
			if err := secbootCheckRecoveryKey(container.DevPath(), rkey); err != nil {
				logger.Noticef("invalid recovery key: no match found for %q: %v", container.ContainerRole(), err)
				return &InvalidRecoveryKeyError{
					Reason:  InvalidRecoveryKeyReasonInvalidValue,
					Message: fmt.Sprintf("invalid recovery key: recovery key does not work for %q", container.ContainerRole()),
				}
			}
			found[container.ContainerRole()] = true
		}
	}

	if !allContainers {
		for _, containerRole := range containerRoles {
			if !found[containerRole] {
				return fmt.Errorf("encrypted container role %q does not exist", containerRole)
			}
		}
	}

	return nil
}

// systemEncrypted reports whether FDE is enabled on the system.
// It returns true if FDE is enabled, or false otherwise.
func (m *FDEManager) systemEncrypted() (bool, error) {
	var s FdeState
	err := m.state.Get(fdeStateKey, &s)
	if err != nil && !errors.Is(err, state.ErrNoState) {
		return false, err
	}

	// Systems with FDE enabled will have a snapd managed primary key
	// with the exception of two legacy scenarios. See comment on type
	// FdeState field PrimaryKeys for details.
	hasPrimaryKey := len(s.PrimaryKeys) > 0
	return hasPrimaryKey, nil
}

func MockDisksDMCryptUUIDFromMountPoint(f func(mountpoint string) (string, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking disks.DMCryptUUIDFromMountPoint can be done only from tests")

	old := disksDMCryptUUIDFromMountPoint
	disksDMCryptUUIDFromMountPoint = f
	return func() {
		disksDMCryptUUIDFromMountPoint = old
	}
}

func MockKeyslotKeyData(keyslot *Keyslot, kd secboot.KeyData) {
	osutil.MustBeTestBinary("mocking Keyslot.keyData can be done only from tests")
	keyslot.keyData = kd
}
