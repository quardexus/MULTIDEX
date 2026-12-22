// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package appbus

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxPermissionStoreBytes int64 = 5 << 20
const maxBundleDecisions = 64

type BundleDecision struct {
	App       string    `json:"app"`
	Revision  string    `json:"revision"`
	Allow     bool      `json:"allow"`
	DecidedAt time.Time `json:"decided_at"`
	Count     int       `json:"count"`
}

type permissionDisk struct {
	Version   int              `json:"version"`
	Grants    []Grant          `json:"grants"`
	Consents  []Consent        `json:"consents"`
	Decisions []BundleDecision `json:"bundle_decisions"`
}

// The coordinator never acquires either store lock. Store operations lock their
// own map, then this coordinator; batch operations lock grants, then consents,
// then the coordinator. Every durable decision uses the same atomic file.
type permissionPersistence struct {
	mu        sync.Mutex
	path      string
	grants    map[string]Grant
	consents  map[string]Consent
	decisions []BundleDecision
}

func newPermissionStores(options Options) (*GrantStore, *ConsentStore, *permissionPersistence, error) {
	p := &permissionPersistence{path: options.PermissionFile}
	if p.path != "" {
		if securematerial.PathsEqual(p.path, options.GrantFile) || securematerial.PathsEqual(p.path, options.ConsentFile) {
			return nil, nil, nil, fmt.Errorf("unified permission file must differ from legacy authority files")
		}
		raw, err := securematerial.ReadBounded(p.path, maxPermissionStoreBytes)
		if err == nil {
			var disk permissionDisk
			d := json.NewDecoder(bytes.NewReader(raw))
			d.DisallowUnknownFields()
			if err = d.Decode(&disk); err != nil {
				return nil, nil, nil, err
			}
			if err = d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return nil, nil, nil, fmt.Errorf("permission snapshot must contain one object")
			}
			if err = p.load(disk); err != nil {
				return nil, nil, nil, err
			}
			if err = retireLegacyPermissionFiles(options); err != nil {
				return nil, nil, nil, err
			}
			g := &GrantStore{path: options.GrantFile, grants: maps.Clone(p.grants), permissions: p}
			c := &ConsentStore{path: options.ConsentFile, consents: maps.Clone(p.consents), permissions: p}
			return g, c, p, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, err
		}
	}
	g, err := NewGrantStore(options.GrantFile)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := NewConsentStore(options.ConsentFile)
	if err != nil {
		return nil, nil, nil, err
	}
	p.grants, p.consents = maps.Clone(g.grants), maps.Clone(c.consents)
	if p.path != "" {
		if err = p.save(p.grants, p.consents, nil); err != nil {
			return nil, nil, nil, err
		}
		if err = retireLegacyPermissionFiles(options); err != nil {
			return nil, nil, nil, err
		}
		g.permissions, c.permissions = p, p
	} else if options.GrantFile != "" || options.ConsentFile != "" {
		// Legacy isolated stores retain their historical single-decision API.
		// A mixed persistent transaction must explicitly configure its one file.
		p = nil
	}
	return g, c, p, nil
}

// Old hosts read the former authority files. Leaving their allow decisions in
// place would resurrect revoked rights on downgrade. Preserve one protected
// migration backup, then neutralize both old stores before serving any calls.
// A restart with an existing unified snapshot repeats retirement so a crash
// between these writes cannot expose a half-migrated authorization service.
func retireLegacyPermissionFiles(options Options) error {
	for _, path := range []string{options.GrantFile, options.ConsentFile} {
		if path == "" {
			continue
		}
		raw, err := securematerial.ReadBounded(path, maxPermissionStoreBytes)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read legacy permission store: %w", err)
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("[]")) {
			continue
		}
		backup := path + ".pre-permission-snapshot-v1.bak"
		if _, err = securematerial.ReadBounded(backup, maxPermissionStoreBytes); errors.Is(err, fs.ErrNotExist) {
			if err = securematerial.AtomicWrite(backup, raw, maxPermissionStoreBytes); err != nil {
				return fmt.Errorf("back up legacy permission store: %w", err)
			}
		} else if err != nil {
			return fmt.Errorf("read legacy permission backup: %w", err)
		}
		if err = securematerial.AtomicWrite(path, []byte("[]\n"), maxPermissionStoreBytes); err != nil {
			return fmt.Errorf("retire legacy permission store: %w", err)
		}
	}
	return nil
}

func (p *permissionPersistence) load(d permissionDisk) error {
	if d.Version != 1 || len(d.Decisions) > maxBundleDecisions {
		return fmt.Errorf("invalid permission snapshot version or receipts")
	}
	p.grants, p.consents = map[string]Grant{}, map[string]Consent{}
	if err := addRecords(p.grants, d.Grants); err != nil {
		return fmt.Errorf("grants: %w", err)
	}
	if err := addRecords(p.consents, d.Consents); err != nil {
		return fmt.Errorf("consents: %w", err)
	}
	seen := map[string]bool{}
	for _, r := range d.Decisions {
		if !appNameRE.MatchString(r.App) || len(r.Revision) != 64 || r.Count < 1 || r.DecidedAt.IsZero() || seen[r.Revision] {
			return fmt.Errorf("invalid permission receipt")
		}
		seen[r.Revision] = true
	}
	p.decisions = append([]BundleDecision{}, d.Decisions...)
	return nil
}

func (p *permissionPersistence) save(grants map[string]Grant, consents map[string]Consent, receipt *BundleDecision) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if grants == nil {
		grants = p.grants
	}
	if consents == nil {
		consents = p.consents
	}
	decisions := append([]BundleDecision{}, p.decisions...)
	if receipt != nil {
		decisions = append(decisions, *receipt)
		if len(decisions) > maxBundleDecisions {
			decisions = decisions[len(decisions)-maxBundleDecisions:]
		}
	}
	d := permissionDisk{Version: 1, Grants: sortedRecords(grants), Consents: sortedRecords(consents), Decisions: decisions}
	if p.path != "" {
		raw, err := json.MarshalIndent(d, "", "  ")
		if err != nil {
			return err
		}
		if err = securematerial.AtomicWrite(p.path, raw, maxPermissionStoreBytes); err != nil {
			return err
		}
	}
	p.grants, p.consents, p.decisions = maps.Clone(grants), maps.Clone(consents), decisions
	return nil
}

func (b *Bus) BundleDecisions() []BundleDecision {
	if b.permissions == nil {
		return []BundleDecision{}
	}
	b.permissions.mu.Lock()
	defer b.permissions.mu.Unlock()
	return append([]BundleDecision{}, b.permissions.decisions...)
}
