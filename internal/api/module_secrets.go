// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/quardexus/multidex/internal/inference"
	"github.com/quardexus/multidex/internal/securematerial"
)

// The secret environment variables of the modules, which the engine leaves to
// its host (dexussrv.SecretStore). Every value is sealed with the data key; the
// names stay readable, so another computer can tell what to enter again. Until
// the migration they are in the plain file of the engine, which older versions
// read; the first start that can open the sealed file deletes it.

const (
	moduleSecretsKind     = "module-secrets"
	moduleSecretsFormat   = "multidex-module-secrets-v2"
	maxModuleSecretsBytes = 8 << 20
)

// moduleSecret is one value: sealed, or plain while it was only entered or comes
// from the plain file.
type moduleSecret struct{ sealed, plain string }

func (v moduleSecret) open() (string, error) {
	if v.sealed == "" {
		return v.plain, nil
	}
	plain, err := securematerial.Open(v.sealed)
	return string(plain), err
}

// moduleSecrets maps modules to their variables.
type moduleSecrets map[string]map[string]moduleSecret

type moduleSecretStore struct {
	path string // the plain file; the sealed one lies next to it

	mu         sync.Mutex
	apps       moduleSecrets
	unreadable error // the whole file; it is never overwritten
}

func openModuleSecretStore(path string) *moduleSecretStore {
	s := &moduleSecretStore{path: path, apps: moduleSecrets{}}
	_ = securematerial.AccessSecretFiles(moduleSecretsKind, func(upgraded bool) error {
		if upgraded {
			s.apps, s.unreadable = readSealedModuleSecrets(s.sealedPath())
			if s.unreadable == nil {
				s.retirePlainFile()
			}
		}
		if !upgraded || securematerial.IsMissing(s.unreadable) {
			s.apps, s.unreadable = readPlainModuleSecrets(s.path)
		}
		return nil
	})
	if securematerial.IsMissing(s.unreadable) {
		s.unreadable = nil
	}
	if s.unreadable != nil {
		log.Printf("Protected material: the secret variables of the modules cannot be read (%v); the modules start without them", s.unreadable)
	}
	return s
}

func (s *moduleSecretStore) sealedPath() string { return securematerial.NewFilePath(s.path) }

// retirePlainFile deletes the plain file once all sealed values open. A folder
// copied to another computer before that still has it: what does not open here
// is taken from it and sealed again.
func (s *moduleSecretStore) retirePlainFile() {
	plain, err := readPlainModuleSecrets(s.path)
	if err != nil {
		return
	}
	locked, found := false, false
	for module, values := range s.apps {
		for name, value := range values {
			if _, err := value.open(); err == nil {
				continue
			} else if old, ok := plain[module][name]; ok && inference.Forgettable(err) {
				values[name], found = old, true
			} else {
				locked = true
			}
		}
	}
	if found {
		if err := s.write(s.apps, true); err != nil {
			log.Printf("Protected material: could not seal the secret variables of the modules for this computer: %v", err)
		}
	}
	if locked || found {
		return
	}
	if err := os.Remove(s.path); err != nil {
		log.Printf("Protected material: could not delete the plain file with the secret variables of the modules: %v", err)
	}
}

// ── What the engine asks for ─────────────────────────────────────────────────

func (s *moduleSecretStore) Names(module string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.apps[module]))
}

func (s *moduleSecretStore) Values(module string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadable != nil {
		return nil, fmt.Errorf("the file with the secret variables cannot be read: %w", s.unreadable)
	}
	values, problems := map[string]string{}, []error{}
	for _, name := range slices.Sorted(maps.Keys(s.apps[module])) {
		value, err := s.apps[module][name].open()
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", name, err))
			continue
		}
		values[name] = value
	}
	return values, errors.Join(problems...)
}

func (s *moduleSecretStore) Change(module string, changes map[string]*string) error {
	return s.update(func(apps moduleSecrets) {
		if apps[module] == nil {
			apps[module] = map[string]moduleSecret{}
		}
		for name, value := range changes {
			if value == nil {
				delete(apps[module], name)
			} else {
				apps[module][name] = moduleSecret{plain: *value}
			}
		}
	})
}

func (s *moduleSecretStore) Forget(module string) error {
	return s.update(func(apps moduleSecrets) { delete(apps, module) })
}

// update writes a changed copy; after an error everything is as it was.
func (s *moduleSecretStore) update(change func(moduleSecrets)) error {
	return securematerial.AccessSecretFiles(moduleSecretsKind, func(upgraded bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.unreadable != nil {
			return fmt.Errorf("the saved secret variables of the modules cannot be read, so they cannot be changed: %w", s.unreadable)
		}
		apps := moduleSecrets{}
		for module, values := range s.apps {
			apps[module] = maps.Clone(values)
		}
		change(apps)
		if err := s.write(apps, upgraded); err != nil {
			return err
		}
		s.apps = apps
		return nil
	})
}

// ── Files ────────────────────────────────────────────────────────────────────

// plainModuleSecretsDoc is the file of the engine (dexus/internal/config).
type plainModuleSecretsDoc struct {
	Version int                          `json:"version"`
	Apps    map[string]map[string]string `json:"apps"`
}

type sealedModuleSecretsDoc struct {
	Format string                       `json:"format"`
	Apps   map[string]map[string]string `json:"apps"`
}

func parsePlainModuleSecrets(raw []byte) (moduleSecrets, error) {
	var doc plainModuleSecretsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", securematerial.ErrCorrupt, err)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("%w: unknown version %d", securematerial.ErrCorrupt, doc.Version)
	}
	return newModuleSecrets(doc.Apps, func(value string) moduleSecret { return moduleSecret{plain: value} }), nil
}

func newModuleSecrets(apps map[string]map[string]string, make func(string) moduleSecret) moduleSecrets {
	out := moduleSecrets{}
	for module, values := range apps {
		out[module] = map[string]moduleSecret{}
		for name, value := range values {
			out[module][name] = make(value)
		}
	}
	return out
}

func readPlainModuleSecrets(path string) (moduleSecrets, error) {
	raw, err := securematerial.ReadBounded(path, maxModuleSecretsBytes)
	if err != nil {
		return nil, err
	}
	return parsePlainModuleSecrets(raw)
}

func readSealedModuleSecrets(path string) (moduleSecrets, error) {
	raw, err := securematerial.ReadBounded(path, maxModuleSecretsBytes)
	if err != nil {
		return nil, err
	}
	var doc sealedModuleSecretsDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %v", securematerial.ErrCorrupt, err)
	}
	if doc.Format != moduleSecretsFormat {
		return nil, fmt.Errorf("%w: unknown format %q", securematerial.ErrCorrupt, doc.Format)
	}
	apps := newModuleSecrets(doc.Apps, func(value string) moduleSecret { return moduleSecret{sealed: value} })
	for module, values := range apps {
		for name, value := range values {
			if value.sealed == "" {
				return nil, fmt.Errorf("%w: %s of %s is empty", securematerial.ErrCorrupt, name, module)
			}
		}
	}
	return apps, nil
}

// write stores apps in the file of the current generation. Values that were
// plain are sealed in apps as well.
func (s *moduleSecretStore) write(apps moduleSecrets, upgraded bool) error {
	path, values := s.path, map[string]map[string]string{}
	for module, variables := range apps {
		if len(variables) == 0 {
			delete(apps, module)
			continue
		}
		values[module] = map[string]string{}
		for name, value := range variables {
			if upgraded && value.sealed == "" {
				sealed, err := securematerial.SealValue([]byte(value.plain))
				if err != nil {
					return fmt.Errorf("seal the secret variable %s of %s: %w", name, module, err)
				}
				value = moduleSecret{sealed: sealed}
				variables[name] = value
			}
			if values[module][name] = value.sealed; !upgraded {
				values[module][name] = value.plain
			}
		}
	}
	var doc any = plainModuleSecretsDoc{Version: 1, Apps: values}
	if upgraded {
		path, doc = s.sealedPath(), sealedModuleSecretsDoc{Format: moduleSecretsFormat, Apps: values}
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := securematerial.AtomicWrite(path, raw, maxModuleSecretsBytes); err != nil {
		// A file that is in place counts, also when the disk did not confirm it.
		if written, readErr := securematerial.ReadBounded(path, maxModuleSecretsBytes); readErr != nil || !bytes.Equal(written, raw) {
			return fmt.Errorf("save the secret variables of the modules: %w", err)
		}
	}
	return nil
}

// migrationStep seals the plain file into the new one, which lies next to it
// until the next start.
func (s *moduleSecretStore) migrationStep() securematerial.MigrationStep {
	return securematerial.MigrationStep{Kind: moduleSecretsKind, OldPath: s.path, Convert: func(raw []byte) (securematerial.MigrationOutcome, error) {
		plain, err := parsePlainModuleSecrets(raw)
		if err != nil {
			return securematerial.OutcomeKept, nil
		}
		if err := s.write(plain, true); err != nil {
			return "", err
		}
		sealed, err := readSealedModuleSecrets(s.sealedPath())
		if err != nil {
			return "", fmt.Errorf("read back the secret variables of the modules: %w", err)
		}
		again, err := parsePlainModuleSecrets(raw)
		if err != nil {
			return "", err
		}
		for module, values := range again {
			for name, value := range values {
				if opened, err := sealed[module][name].open(); err != nil || opened != value.plain {
					return "", fmt.Errorf("the secret variable %s of %s does not read back", name, module)
				}
			}
		}
		return securematerial.OutcomeConverted, nil
	}}
}

// ── Security settings ────────────────────────────────────────────────────────

// lockedModule names the variables of one module that cannot be opened here.
type lockedModule struct {
	Module string   `json:"module"`
	Names  []string `json:"names"`
}

func (s *moduleSecretStore) locked() (securematerial.LockedSecrets, []lockedModule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	report := securematerial.LockedSecrets{Kind: moduleSecretsKind, File: filepath.Base(s.sealedPath())}
	modules := []lockedModule{}
	if s.unreadable != nil {
		report.WholeFile = true
		report.Count(s.unreadable)
		return report, modules
	}
	for _, module := range slices.Sorted(maps.Keys(s.apps)) {
		var names []string
		for _, name := range slices.Sorted(maps.Keys(s.apps[module])) {
			if _, err := s.apps[module][name].open(); err != nil {
				report.Count(err)
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			modules = append(modules, lockedModule{Module: module, Names: names})
		}
	}
	return report, modules
}

// forgetUnavailable drops the values that cannot be opened here. The file as it
// was is kept aside.
func (s *moduleSecretStore) forgetUnavailable() (count int, aside string, err error) {
	err = securematerial.AccessSecretFiles(moduleSecretsKind, func(upgraded bool) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		path := s.path
		if upgraded {
			path = s.sealedPath()
		}
		if s.unreadable != nil {
			if !inference.Forgettable(s.unreadable) {
				return nil
			}
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				path = s.path // the migration could not read it either
			}
			moved, err := securematerial.MoveAside(path)
			if err != nil {
				return err
			}
			count, aside, s.apps, s.unreadable = 1, filepath.Base(moved), moduleSecrets{}, nil
			return nil
		}
		kept := moduleSecrets{}
		for module, values := range s.apps {
			kept[module] = map[string]moduleSecret{}
			for name, value := range values {
				if _, err := value.open(); inference.Forgettable(err) {
					count++
				} else {
					kept[module][name] = value
				}
			}
		}
		if count == 0 {
			return nil
		}
		raw, err := securematerial.ReadBounded(path, maxModuleSecretsBytes)
		if err != nil {
			return err
		}
		copyPath := path + ".forgotten-" + time.Now().UTC().Format("20060102T150405.000Z")
		if err := securematerial.AtomicWrite(copyPath, raw, maxModuleSecretsBytes); err != nil {
			return fmt.Errorf("keep the forgotten secret variables aside: %w", err)
		}
		if err := s.write(kept, upgraded); err != nil {
			_ = os.Remove(copyPath)
			return err
		}
		aside, s.apps = filepath.Base(copyPath), kept
		return nil
	})
	if err != nil {
		return 0, "", err
	}
	return count, aside, nil
}

// ── Transfer to another computer ─────────────────────────────────────────────

// transferModule carries the secret variables of one module in a transfer file.
type transferModule struct {
	Module string            `json:"module"`
	Env    map[string]string `json:"env"`
}

// transferable returns everything that opens here, and the number of variables.
func (s *moduleSecretStore) transferable() ([]transferModule, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []transferModule
	count := 0
	for _, module := range slices.Sorted(maps.Keys(s.apps)) {
		env := map[string]string{}
		for name, value := range s.apps[module] {
			if plain, err := value.open(); err == nil {
				env[name] = plain
			}
		}
		if len(env) > 0 {
			out = append(out, transferModule{Module: module, Env: env})
			count += len(env)
		}
	}
	return out, count
}

// moduleSecretImport says what a transfer file changed.
type moduleSecretImport struct {
	Loaded int `json:"loaded"`
	// Kept counts the variables that this Multidex can open: they stay.
	Kept int `json:"kept"`
	// Skipped names the modules that are not installed here or refused the
	// variables.
	Skipped []string `json:"skipped"`
}

func (s *Server) importModuleSecrets(modules []transferModule) moduleSecretImport {
	result := moduleSecretImport{Skipped: []string{}}
	for _, module := range modules {
		present, _ := s.moduleSecrets.Values(module.Module)
		changes := map[string]*string{}
		for name, value := range module.Env {
			if _, ok := present[name]; ok {
				result.Kept++
			} else {
				changes[name] = &value
			}
		}
		if len(changes) == 0 {
			continue
		}
		if err := s.dexus.SetModuleSecrets(module.Module, changes); err != nil {
			log.Printf("Secrets transfer: the secret variables of %q were not loaded: %v", strings.ToValidUTF8(module.Module, "?"), err)
			result.Skipped = append(result.Skipped, module.Module)
			continue
		}
		result.Loaded += len(changes)
	}
	return result
}
