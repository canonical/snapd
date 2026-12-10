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

package main_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/asserts/sysdb"
	main "github.com/snapcore/snapd/cmd/snap-bootstrap"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/seed"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/integrity"
)

// Import the installation seed's signed assertions into a real filesystem
// store, as snapd would before clearing the recovery system label.
func (s *initramfsMountsSuite) installBootAssertions(c *C, root string) *asserts.Database {
	// Only the test root is predefined; boot must verify intermediate keys.
	s.AddCleanup(sysdb.InjectTrusted([]asserts.Assertion{s.StoreSigning.TrustedKey}))
	bs, err := asserts.OpenFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"))
	c.Assert(err, IsNil)
	db, err := asserts.OpenDatabase(&asserts.DatabaseConfig{Backstore: bs, Trusted: s.StoreSigning.Trusted})
	c.Assert(err, IsNil)
	sd, err := seed.Open(s.seedDir, s.sysLabel)
	c.Assert(err, IsNil)
	c.Assert(sd.LoadAssertions(db, func(batch *asserts.Batch) error { return batch.CommitTo(db, nil) }), IsNil)
	return db
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegritySources(c *C) {
	c.Assert(os.RemoveAll(s.seedDir), IsNil)
	id := asserts.IntegrityData{Type: "dm-verity", Version: 1, HashAlg: "sha256", DataBlockSize: 4096, HashBlockSize: 4096, Digest: strings.Repeat("d", 64), Salt: strings.Repeat("f", 64)}
	s.setupSeedWithIntegrityData(c, []asserts.IntegrityData{id})
	root := c.MkDir()
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20, snap.TypeGadget: s.gadget, snap.TypeKernel: s.kernel, snap.TypeSnapd: s.snapd}
	expected := make(map[snap.Type]*integrity.IntegrityDataParams)
	for typ, name := range map[snap.Type]string{snap.TypeBase: "core20", snap.TypeGadget: "pc"} {
		expected[typ] = &integrity.IntegrityDataParams{Type: id.Type, Version: id.Version, HashAlg: id.HashAlg, Digest: id.Digest, Salt: id.Salt, DataBlockSize: 4096, HashBlockSize: 4096, DataBlocks: s.AssertedSnapRevision(name).SnapSize() / 4096}
	}
	// First run: no installed store yet.
	got, err := main.RunBootSnapIntegrity(s.model, s.sysLabel, root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, expected)
	s.installBootAssertions(c, root)
	c.Assert(os.RemoveAll(s.seedDir), IsNil)
	// Subsequent run: no seed or snap blobs to consult.
	got, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, expected)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityFirstRunMismatch(c *C) {
	root := c.MkDir()
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20r2}
	_, err := main.RunBootSnapIntegrity(s.model, s.sysLabel, root, mounts)
	c.Check(err, ErrorMatches, `selected base does not match recovery system .*`)
	h := s.model.Headers()
	h["model"] = "other-model"
	other := s.Brands.Model("my-brand", "other-model", h)
	_, err = main.RunBootSnapIntegrity(other, s.sysLabel, root, mounts)
	c.Check(err, ErrorMatches, `boot model does not match recovery system .*`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityNoSupportedMounts(c *C) {
	root := c.MkDir()
	for _, mounts := range []map[snap.Type]snap.PlaceInfo{
		nil,
		{snap.TypeKernel: s.kernel, snap.TypeSnapd: s.snapd},
	} {
		for _, label := range []string{"", "missing-seed"} {
			got, err := main.RunBootSnapIntegrity(s.model, label, root, mounts)
			c.Assert(err, IsNil)
			c.Check(got, DeepEquals, map[snap.Type]*integrity.IntegrityDataParams{})
		}
	}
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityPredefinedModelMismatch(c *C) {
	root := c.MkDir()
	s.installBootAssertions(c, root)
	// The fetcher skips a model whose reference is already predefined.
	s.AddCleanup(sysdb.InjectGeneric([]asserts.Assertion{s.model}))
	h := s.model.Headers()
	h["revision"] = "1"
	bootModel := s.Brands.Model(s.model.BrandID(), s.model.Model(), h)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20}
	_, err := main.RunBootSnapIntegrity(bootModel, "", root, mounts)
	c.Check(err, ErrorMatches, `boot model differs from verified assertion`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityAfterKeyExpiry(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	// Model admission in the past so the real boot-time clock is after expiry.
	installedAt := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	until := installedAt.Add(24 * time.Hour)
	key, _ := assertstest.GenerateKey(752)
	c.Assert(s.StoreSigning.ImportKey(key), IsNil)
	expiringKey := assertstest.NewAccountKey(s.StoreSigning.RootSigning, s.StoreSigning.TrustedAccount, map[string]any{
		"name": "retired-store", "since": installedAt.Format(time.RFC3339), "until": until.Format(time.RFC3339),
	}, key.PublicKey(), "")
	c.Assert(db.Add(expiringKey), IsNil)
	id := asserts.IntegrityData{Type: "dm-verity", Version: 1, HashAlg: "sha256", DataBlockSize: 4096, HashBlockSize: 4096, Digest: strings.Repeat("d", 64), Salt: strings.Repeat("f", 64)}
	_, template := s.MakeAssertedSnapWithIntegrityData(c, "name: core20\nversion: 2\ntype: base", nil, snap.R(2), []asserts.IntegrityData{id}, "canonical")
	h := template.Headers()
	h["timestamp"] = installedAt.Format(time.RFC3339)
	rev, err := s.StoreSigning.Sign(asserts.SnapRevisionType, h, nil, expiringKey.PublicKeyID())
	c.Assert(err, IsNil)
	db.SetEarliestTime(installedAt)
	c.Assert(db.Add(rev), IsNil)

	db.SetEarliestTime(time.Time{}) // use the current clock again
	c.Assert(db.Check(rev), ErrorMatches, `.*expired.*`)
	// The same revision remains bootable after its signing key expires.
	got, err := main.RunBootSnapIntegrity(s.model, "", root, map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20r2})
	c.Assert(err, IsNil)
	c.Assert(got[snap.TypeBase], NotNil)
	c.Check(got[snap.TypeBase].Digest, Equals, id.Digest)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityRejectsInvalidSignatures(c *C) {
	root := c.MkDir()
	s.installBootAssertions(c, root)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20}
	model, err := asserts.Decode(bytes.Replace(asserts.Encode(s.model), []byte("model: "+s.model.Model()+"\n"), []byte("model: modified-model\n"), 1))
	c.Assert(err, IsNil)
	_, err = main.RunBootSnapIntegrity(model.(*asserts.Model), "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify boot model: .*signature verification.*`)

	// Simulate an installed record changed after admission, retaining its signature.
	id := asserts.IntegrityData{Type: "dm-verity", Version: 1, HashAlg: "sha256", DataBlockSize: 4096, HashBlockSize: 4096, Digest: strings.Repeat("d", 64), Salt: strings.Repeat("f", 64)}
	_, rev := s.MakeAssertedSnapWithIntegrityData(c, "name: core20\nversion: 2\ntype: base", nil, snap.R(2), []asserts.IntegrityData{id}, "canonical")
	modified, err := asserts.Decode(bytes.Replace(asserts.Encode(rev), []byte(id.Digest), []byte(strings.Repeat("a", 64)), 1))
	c.Assert(err, IsNil)
	bs, err := asserts.OpenFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"))
	c.Assert(err, IsNil)
	c.Assert(bs.Put(modified.Type(), modified), IsNil)
	mounts[snap.TypeBase] = s.core20r2
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify installed base "core20_2.snap": .*signature verification.*`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityRejectsInvalidRevisionSigningKey(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	// Give just the selected revision its own key, so verifying the model
	// and snap declaration cannot encounter the broken chain first.
	key, _ := assertstest.GenerateKey(752)
	c.Assert(s.StoreSigning.ImportKey(key), IsNil)
	orig := s.AssertedSnapRevision("core20")
	signer := assertstest.NewAccountKey(s.StoreSigning.RootSigning, s.StoreSigning.TrustedAccount, map[string]any{
		"name": "revision-signer", "since": "2020-01-01T00:00:00Z",
	}, key.PublicKey(), "")
	c.Assert(db.Add(signer), IsNil)
	h := orig.Headers()
	h["revision"] = "1"
	rev, err := s.StoreSigning.Sign(asserts.SnapRevisionType, h, nil, signer.PublicKeyID())
	c.Assert(err, IsNil)
	c.Assert(db.Add(rev), IsNil)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20}
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Assert(err, IsNil)

	// Bump the account-key revision without re-signing it. Its public key
	// still verifies the snap-revision, but its root signature is now invalid.
	modified, err := asserts.Decode(bytes.Replace(asserts.Encode(signer), []byte("name: revision-signer\n"), []byte("name: revision-signer\nrevision: 1\n"), 1))
	c.Assert(err, IsNil)
	bs, err := asserts.OpenFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"))
	c.Assert(err, IsNil)
	c.Assert(bs.Put(modified.Type(), modified), IsNil)
	c.Assert(db.Check(rev), IsNil)
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify installed base "core20_1.snap": .*signature verification.*`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityMissingModelBase(c *C) {
	root := c.MkDir()
	s.installBootAssertions(c, root)
	// Legacy models can omit the base header.
	model := s.Brands.Model(s.model.BrandID(), "legacy-model", map[string]any{
		"architecture": s.model.Architecture(),
		"kernel":       s.model.Kernel(),
		"gadget":       s.model.Gadget(),
	})
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20}
	_, err := main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify installed base "core20_1.snap": boot model does not specify a corresponding snap for "core20"`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityDelegatedProvenance(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	decl, rev := s.MakeAssertedDelegatedSnap(c, "name: core20\nversion: 2\ntype: base\nprovenance: delegated", nil, snap.R(2), "canonical", "my-brand", "delegated", "", map[string]any{
		"account-id": "my-brand",
		"provenance": []any{"delegated"},
		"on-store":   []any{"brand-store"},
	})
	h := decl.Headers()
	h["revision"] = "1"
	updated, err := s.StoreSigning.Sign(asserts.SnapDeclarationType, h, nil, "")
	c.Assert(err, IsNil)
	c.Assert(db.Add(updated), IsNil)
	c.Assert(db.Add(rev), IsNil)
	// During a remodel the installed DB can already contain the next model.
	// Only the model selected for this boot can authorize the delegate.
	h = s.model.Headers()
	h["revision"] = "1"
	h["store"] = "brand-store"
	model := s.Brands.Model(s.model.BrandID(), s.model.Model(), h)
	c.Assert(db.Add(model), IsNil)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20r2}
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify installed base "core20_2.snap": snap "core20" revision assertion with provenance "delegated" is not signed by an authority authorized on this device: my-brand`)

	_, err = main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Check(err, IsNil)

	h["store"] = "device-store"
	model = s.Brands.Model(s.model.BrandID(), s.model.Model(), h)
	store, err := s.StoreSigning.Sign(asserts.StoreType, map[string]any{
		"store": model.Store(), "operator-id": model.BrandID(), "timestamp": h["timestamp"],
		"friendly-stores": []any{"brand-store"},
	}, nil, "")
	c.Assert(err, IsNil)
	c.Assert(db.Add(store), IsNil)
	_, err = main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Check(err, IsNil)

	// The related-store authorization must itself have a valid signature.
	modified, err := asserts.Decode(bytes.Replace(asserts.Encode(store), []byte("store: device-store\n"), []byte("revision: 1\nstore: device-store\n"), 1))
	c.Assert(err, IsNil)
	bs, err := asserts.OpenFSBackstore(filepath.Join(dirs.SnapdStateDir(root), "assertions"))
	c.Assert(err, IsNil)
	c.Assert(bs.Put(modified.Type(), modified), IsNil)
	_, err = main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Check(err, ErrorMatches, `.*signature verification.*`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityInstalledSelection(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeBase: s.core20}
	got, err := main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, map[snap.Type]*integrity.IntegrityDataParams{snap.TypeBase: nil})
	mounts[snap.TypeBase] = s.core20r2
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(errors.Is(err, &asserts.NotFoundError{}), Equals, true)
	mounts[snap.TypeBase] = s.gadget
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(err, ErrorMatches, `cannot verify installed base "pc_1.snap": snap "pc" does not match snap "core20" specified by the boot model`)

	// Keep revision 1 installed while adding a signed try revision. Only
	// revision 2 has verity parameters. Selecting 1 again models rollback.
	id := asserts.IntegrityData{Type: "dm-verity", Version: 1, HashAlg: "sha256", DataBlockSize: 4096, HashBlockSize: 4096, Digest: strings.Repeat("a", 64), Salt: strings.Repeat("b", 64)}
	_, rev := s.MakeAssertedSnapWithIntegrityData(c, "name: core20\nversion: 2\ntype: base", nil, snap.R(2), []asserts.IntegrityData{id}, "canonical")
	c.Assert(db.Add(rev), IsNil)
	mounts[snap.TypeBase] = s.core20r2
	got, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Assert(got[snap.TypeBase], NotNil)
	c.Check(got[snap.TypeBase].Digest, Equals, id.Digest)
	mounts[snap.TypeBase] = s.core20
	got, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, map[snap.Type]*integrity.IntegrityDataParams{snap.TypeBase: nil})
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityDangerousModel(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	h := s.model.Headers()
	h["grade"] = "dangerous"
	for _, entry := range h["snaps"].([]any) {
		delete(entry.(map[string]any), "id")
	}
	// This model is signed by the installed brand key, but is not itself
	// the signed-grade model imported into the installed DB.
	model := s.Brands.Model("my-brand", "my-model", h)
	mounts := map[snap.Type]snap.PlaceInfo{snap.TypeGadget: s.gadget}
	got, err := main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, map[snap.Type]*integrity.IntegrityDataParams{snap.TypeGadget: nil})

	// Even on dangerous, two valid declarations for the same name cannot
	// establish an identity if the model supplies no ID.
	decl, err := s.StoreSigning.Find(asserts.SnapDeclarationType, map[string]string{"series": model.Series(), "snap-id": s.AssertedSnapID("pc")})
	c.Assert(err, IsNil)
	h = decl.Headers()
	h["snap-id"] = strings.Repeat("z", 32)
	other, err := s.StoreSigning.Sign(asserts.SnapDeclarationType, h, nil, "")
	c.Assert(err, IsNil)
	c.Assert(db.Add(other), IsNil)
	_, err = main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Check(err, ErrorMatches, `.*ambiguous snap declaration for "pc"`)

	mounts[snap.TypeGadget], err = snap.ParsePlaceInfoFromSnapFileName("pc_x1.snap")
	c.Assert(err, IsNil)
	got, err = main.RunBootSnapIntegrity(model, "", root, mounts)
	c.Assert(err, IsNil)
	c.Check(got, DeepEquals, map[snap.Type]*integrity.IntegrityDataParams{snap.TypeGadget: nil})
	_, err = main.RunBootSnapIntegrity(s.model, "", root, mounts)
	c.Check(err, ErrorMatches, `.*expected an asserted revision`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegrityAmbiguousRevision(c *C) {
	root := c.MkDir()
	db := s.installBootAssertions(c, root)
	h := s.AssertedSnapRevision("pc").Headers()
	h["snap-sha3-384"] = strings.Repeat("A", 64)
	other, err := s.StoreSigning.Sign(asserts.SnapRevisionType, h, nil, "")
	c.Assert(err, IsNil)
	c.Assert(db.Add(other), IsNil)
	_, err = main.RunBootSnapIntegrity(s.model, "", root, map[snap.Type]snap.PlaceInfo{snap.TypeGadget: s.gadget})
	c.Check(err, ErrorMatches, `.*multiple snap-revision assertions found.*`)
}

func (s *initramfsMountsSuite) TestRunBootSnapIntegritySkipsClassic(c *C) {
	model := s.StoreSigning.GenericClassicModel
	for _, label := range []string{"", "missing-seed"} {
		got, err := main.RunBootSnapIntegrity(model, label, c.MkDir(), map[snap.Type]snap.PlaceInfo{snap.TypeGadget: s.gadget})
		c.Assert(err, IsNil)
		c.Check(got, IsNil)
	}
}
