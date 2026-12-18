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
	"github.com/snapcore/snapd/release"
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

	var assertedTypes []snap.Type
	for _, typ := range types {
		pi := mounts[typ]
		if pi.SnapRevision().Local() && model.Grade() == asserts.ModelDangerous {
			// A local revision has no snap-revision assertion.
			params[typ] = nil
			continue
		}
		assertedTypes = append(assertedTypes, typ)
	}
	if len(assertedTypes) == 0 {
		return params, nil
	}

	installed, err := openInstalledSnapAssertions(root)
	if err != nil {
		return nil, err
	}
	for _, typ := range assertedTypes {
		pi := mounts[typ]
		params[typ], err = installed.integrityFor(pi)
		if err != nil {
			return nil, fmt.Errorf("cannot verify installed %s %q: %w", typ, pi.Filename(), err)
		}
	}
	return params, nil
}

type installedSnapAssertions struct {
	source   asserts.RODatabase
	verified asserts.RODatabase
	fetcher  asserts.Fetcher
}

// openInstalledSnapAssertions opens the assertion database on ubuntu-data
// to verify the integrity data of the installed base and gadget snaps
// selected for boot. The root argument must point to the writable system
// root (the system-data directory on ubuntu-data).
//
// Assertions read from disk are treated as untrusted until verified
// against trusted assertions.
func openInstalledSnapAssertions(root string) (*installedSnapAssertions, error) {
	opts := &asserts.FsBackstoreOptions{ReadOnly: true}
	bs, err := asserts.OpenFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"), opts)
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
	retrieve := func(ref *asserts.Ref) (asserts.Assertion, error) {
		return ref.Resolve(source.Find)
	}
	f := asserts.NewFetcher(trustedDB, retrieve, trustedDB.Add)
	return &installedSnapAssertions{source: source, verified: trustedDB, fetcher: f}, nil
}

// integrityFor returns the integrity parameters for the given snap from
// its verified snap-revision assertion, or nil if the assertion contains
// no integrity data.
//
// During a remodel the selected essential snaps can belong to different
// models. Snapd checks device scope at admission, so here we authenticate
// the integrity data for each selected filename independently.
func (a *installedSnapAssertions) integrityFor(pi snap.PlaceInfo) (*integrity.IntegrityDataParams, error) {
	rev := pi.SnapRevision()
	if !rev.Store() {
		return nil, fmt.Errorf("expected an asserted revision")
	}
	name := pi.SnapName().String()
	decls, err := a.source.FindMany(asserts.SnapDeclarationType, map[string]string{"series": release.Series, "snap-name": name})
	if err != nil {
		return nil, err
	}
	if len(decls) != 1 {
		return nil, fmt.Errorf("ambiguous snap declaration for %q", name)
	}
	id := decls[0].(*asserts.SnapDeclaration).SnapID()
	candidate, err := snapasserts.FindSnapRevisionByID(a.source, id, rev)
	if err != nil {
		return nil, err
	}
	if err := a.fetcher.Save(candidate); err != nil {
		return nil, err
	}
	// Obtain integrity mount parameters solely from verified assertions.
	record, err := candidate.Ref().Resolve(a.verified.Find)
	if err != nil {
		return nil, err
	}
	verifiedRevision := record.(*asserts.SnapRevision)
	if verifiedRevision.SnapID() != id || verifiedRevision.SnapRevision() != rev.N {
		return nil, fmt.Errorf("verified snap revision does not match %q", pi.Filename())
	}
	// The declaration is a prerequisite of the revision. Check the name
	// against the verified copy, not the candidate used to discover the ID.
	_, err = a.verified.Find(asserts.SnapDeclarationType, map[string]string{
		"series": release.Series, "snap-id": id, "snap-name": name,
	})
	if err != nil {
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
