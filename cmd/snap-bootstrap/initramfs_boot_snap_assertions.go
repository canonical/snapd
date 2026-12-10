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

package main

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/asserts/sysdb"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/integrity"
	"github.com/snapcore/snapd/timings"
)

func (mst *initramfsMountsState) runBootSnapIntegrity(model *asserts.Model, label, root string, mounts map[snap.Type]snap.PlaceInfo) (map[snap.Type]*integrity.IntegrityDataParams, error) {
	// Classic/hybrid boot from the host rootfs and have a different seeding
	// contract. Azure CVM uses partition verity and does not enter this path.
	if model.Classic() {
		return nil, nil
	}
	params := make(map[snap.Type]*integrity.IntegrityDataParams)
	var types []snap.Type
	for _, typ := range []snap.Type{snap.TypeBase, snap.TypeGadget} {
		if pi := mounts[typ]; pi != nil {
			types = append(types, typ)
		}
	}
	// An empty type list would make LoadEssentialMeta load all essentials.
	if len(types) == 0 {
		return params, nil
	}
	if label != "" {
		s, err := mst.LoadSeed(label)
		if err != nil {
			return nil, err
		}
		// Before using the seed's hashes, make sure the seed describes the
		// same model and snap files we're about to boot.
		if !bytes.Equal(asserts.Encode(s.Model()), asserts.Encode(model)) {
			return nil, fmt.Errorf("boot model does not match recovery system %q", label)
		}
		if err := s.LoadEssentialMeta(types, timings.New(nil)); err != nil {
			return nil, err
		}
		for _, sn := range s.EssentialSnaps() {
			pi := mounts[sn.EssentialType]
			if pi == nil || sn.PlaceInfo().Filename() != pi.Filename() {
				return nil, fmt.Errorf("selected %s does not match recovery system %q", sn.EssentialType, label)
			}
			params[sn.EssentialType] = sn.IntegrityDataParams
		}
		return params, nil
	}

	installed, err := openBootSnapAssertions(root, model)
	if err != nil {
		return nil, err
	}
	for _, typ := range types {
		pi := mounts[typ]
		ms := model.BaseSnap()
		if typ == snap.TypeGadget {
			ms = model.GadgetSnap()
		}
		params[typ], err = installed.integrityFor(model, ms, pi)
		if err != nil {
			return nil, fmt.Errorf("cannot verify installed %s %q: %w", typ, pi.Filename(), err)
		}
	}
	return params, nil
}

type bootSnapAssertions struct {
	source   asserts.RODatabase
	verified asserts.RODatabase
	fetcher  asserts.Fetcher
}

func openBootSnapAssertions(root string, model *asserts.Model) (*bootSnapAssertions, error) {
	bs, err := asserts.OpenReadOnlyFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"))
	if err != nil {
		return nil, err
	}
	source, err := asserts.OpenDatabase(&asserts.DatabaseConfig{Backstore: bs})
	if err != nil {
		return nil, err
	}
	// Records on ubuntu-data are candidates only. Resolve signing keys and
	// prerequisites recursively, adding each to a separate verification DB.
	trustedDB, err := asserts.OpenDatabase(&asserts.DatabaseConfig{
		Backstore: asserts.NewMemoryBackstore(), Trusted: sysdb.Trusted(),
		OtherPredefined: append(sysdb.Generic(), asserts.Builtin()...),
		// Check the signed timestamp, not the current time: expiry after
		// installation must not prevent an already admitted snap from booting.
		Checkers: []asserts.Checker{
			asserts.CheckSignature,
			asserts.CheckTimestampVsSigningKeyValidity,
			asserts.CheckCrossConsistency,
		},
	})
	if err != nil {
		return nil, err
	}
	f := asserts.NewFetcher(trustedDB, func(ref *asserts.Ref) (asserts.Assertion, error) {
		a, err := ref.Resolve(source.Find)
		if err != nil {
			return nil, err
		}
		return a, nil
	}, trustedDB.Add)
	// During a remodel, ubuntu-data may already contain the next model
	// revision. This boot still uses the model from ubuntu-boot.
	if err := f.Save(model); err != nil {
		return nil, fmt.Errorf("cannot verify boot model: %w", err)
	}
	verifiedModel, err := model.Ref().Resolve(trustedDB.Find)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(asserts.Encode(verifiedModel), asserts.Encode(model)) {
		return nil, fmt.Errorf("boot model differs from verified assertion")
	}
	// The model can name a store without a store assertion. If one is
	// installed, verify it before using its list of related stores to
	// decide which signers are allowed on this device.
	if store := model.Store(); store != "" {
		a, err := source.Find(asserts.StoreType, map[string]string{"store": store})
		if err != nil && !errors.Is(err, &asserts.NotFoundError{}) {
			return nil, err
		}
		if a != nil {
			if err := f.Save(a); err != nil {
				return nil, err
			}
		}
	}
	return &bootSnapAssertions{source: source, verified: trustedDB, fetcher: f}, nil
}

func (a *bootSnapAssertions) integrityFor(model *asserts.Model, ms *asserts.ModelSnap, pi snap.PlaceInfo) (*integrity.IntegrityDataParams, error) {
	if ms == nil {
		return nil, fmt.Errorf("boot model does not specify a corresponding snap for %q", pi.InstanceName())
	}
	if ms.SnapName().AsInstanceName() != pi.InstanceName() {
		return nil, fmt.Errorf("snap %q does not match snap %q specified by the boot model", pi.InstanceName(), ms.SnapName())
	}
	rev := pi.SnapRevision()
	if rev.Local() && model.Grade() == asserts.ModelDangerous {
		// A local revision has no snap-revision assertion to look up.
		return nil, nil
	}
	if !rev.Store() {
		return nil, fmt.Errorf("expected an asserted revision")
	}
	id := ms.SnapID
	if id == "" {
		if model.Grade() != asserts.ModelDangerous {
			return nil, fmt.Errorf("boot model does not specify a snap ID")
		}
		// Find the snap declaration for this snap to obtain its snap ID.
		decls, err := a.source.FindMany(asserts.SnapDeclarationType, map[string]string{"series": model.Series(), "snap-name": ms.Name})
		if err != nil {
			return nil, err
		}
		if len(decls) != 1 {
			return nil, fmt.Errorf("ambiguous snap declaration for %q", ms.Name)
		}
		id = decls[0].(*asserts.SnapDeclaration).SnapID()
	}
	candidate, err := snapasserts.FindSnapRevisionByID(a.source, id, rev)
	if err != nil {
		return nil, err
	}
	if err := a.fetcher.Save(candidate); err != nil {
		return nil, err
	}
	// Obtain mount parameters solely from verified assertions. With verity,
	// the signed root hash authenticates the installed data as it is read.
	record, err := candidate.Ref().Resolve(a.verified.Find)
	if err != nil {
		return nil, err
	}
	si := &snap.SideInfo{RealName: ms.Name, SnapID: id, Revision: rev}
	verifiedRevision := record.(*asserts.SnapRevision)
	// A signer may be allowed to sign this snap for one store but not ours.
	if err := snapasserts.CheckRevisionIdentity(ms.Name, si, verifiedRevision, model, a.verified); err != nil {
		return nil, err
	}
	params, err := integrity.NewIntegrityDataParamsFromRevision(verifiedRevision)
	if errors.Is(err, integrity.ErrNoIntegrityDataFoundInRevision) {
		// Currently integrity data are not enforced therefore errors returned
		// when integrity data are not found for a snap revision are ignored.
		return nil, nil
	}
	return params, nil
}
