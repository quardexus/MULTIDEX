// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

const maxModuleNamespaceBytes int64 = 1 << 20

// moduleNamespaces: after an app was removed, its name can pass to another
// publisher. What is kept under the name (the data folder, the conversations
// and the memory of the app's agents) stays with the publisher it came from;
// each later publisher of the name gets a namespace of its own.
type moduleNamespaces struct {
	mu     sync.Mutex
	path   string
	apps   map[string]map[string]string // app, publisher key ("" once removed): namespace
	unread error
}

func openModuleNamespaces(path string) (*moduleNamespaces, error) {
	store := &moduleNamespaces{path: path, apps: map[string]map[string]string{}}
	raw, err := securematerial.ReadBounded(path, maxModuleNamespaceBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return store, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &store.apps)
	}
	if store.apps == nil {
		store.apps = map[string]map[string]string{}
	}
	store.unread = err
	return store, err
}

// of with an empty key answers for the app that was removed last.
func (n *moduleNamespaces) of(app, key string) string {
	if n != nil {
		n.mu.Lock()
		defer n.mu.Unlock()
		if space := n.apps[app][key]; space != "" {
			return space
		}
	}
	return app
}

// claim records the namespace of the publisher whose package is being installed.
// live is the publisher key of the app it replaces, if there is one: a package
// that was admitted over a live app continues it.
func (n *moduleNamespaces) claim(app, key, live string) error {
	return n.change(app, func(spaces map[string]string) {
		delete(spaces, "")
		if live != "" && spaces[live] == "" {
			spaces[live] = app
		}
		switch {
		case live != "":
			spaces[key] = spaces[live]
		case spaces[key] != "":
		case len(spaces) == 0:
			spaces[key] = app
		default:
			sum := sha256.Sum256([]byte(key))
			spaces[key] = app + "-" + hex.EncodeToString(sum[:])
		}
	})
}

// retire remembers whose data stays when the app is removed.
func (n *moduleNamespaces) retire(app, key string) error {
	return n.change(app, func(spaces map[string]string) {
		if spaces[key] == "" {
			spaces[key] = app
		}
		spaces[""] = spaces[key]
	})
}

// forget releases a namespace whose data has been deleted.
func (n *moduleNamespaces) forget(app, space string) error {
	return n.change(app, func(spaces map[string]string) {
		maps.DeleteFunc(spaces, func(_, kept string) bool { return kept == space })
	})
}

func (n *moduleNamespaces) change(app string, edit func(spaces map[string]string)) error {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	spaces := map[string]string{}
	maps.Copy(spaces, n.apps[app])
	edit(spaces)
	if maps.Equal(spaces, n.apps[app]) {
		return nil
	}
	if n.unread != nil {
		return fmt.Errorf("%s cannot be read: %w", filepath.Base(n.path), n.unread)
	}
	apps := maps.Clone(n.apps)
	apps[app] = spaces
	if len(spaces) == 0 {
		delete(apps, app)
	}
	raw, err := json.MarshalIndent(apps, "", "  ")
	if err == nil {
		err = securematerial.AtomicWrite(n.path, raw, maxModuleNamespaceBytes)
	}
	if err != nil {
		return fmt.Errorf("save the namespace of %q: %w", app, err)
	}
	n.apps = apps
	return nil
}

var foreignNamespaceRe = regexp.MustCompile(`^(.+)-[0-9a-f]{64}$`)

// namespaceApp is the app name behind a namespace.
func namespaceApp(space string) string {
	if match := foreignNamespaceRe.FindStringSubmatch(space); match != nil {
		return match[1]
	}
	return space
}

// moduleNamespace also answers for a removed app until its name is used again.
func (s *Server) moduleNamespace(name string) string {
	return s.moduleNamespaces.of(name, s.livePublisherKey(name))
}

func (s *Server) livePublisherKey(name string) string {
	if s.moduleLineages == nil {
		return ""
	}
	receipt, _ := s.moduleLineages.entry(name)
	if receipt.Tombstoned {
		return ""
	}
	return receipt.AuthorKey
}

func (s *Server) appAgentOwner(name string) agent.AgentOwner {
	return agent.AgentOwner{Kind: "app", ID: s.moduleNamespace(name)}
}

// agentOwnerInstalled: the publisher this owner belongs to still has its app here.
func (s *Server) agentOwnerInstalled(space string) bool {
	name := namespaceApp(space)
	return s.applicationInstalled(name) && s.moduleNamespace(name) == space
}

// deleteApplicationAgents removes the conversations, files and memory of the app's agents.
func (s *Server) deleteApplicationAgents(name string) error {
	if s.conversations == nil {
		log.Printf("Warning: the conversations of the agents of %q stay: their storage is not available", name)
		return nil
	}
	owner := s.appAgentOwner(name)
	ids, err := s.conversations.HistoryIDsOwner(owner)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.deleteConversation(id); err != nil {
			var failure *agent.Error
			if !errors.As(err, &failure) || failure.Code != "not_found" {
				return err
			}
		}
	}
	if err := s.conversations.ReleaseNativeSources(owner); err != nil {
		return err
	}
	return s.conversations.ForgetOwnerMemory(owner)
}

// moduleKeptStateDir holds the state files a removed app kept inside its own
// folder, until the same publisher's app is installed again.
func (s *Server) moduleKeptStateDir(space string) string {
	return filepath.Join(s.moduleDataRoot(), ".kept-state", space)
}

func (s *Server) forgetKeptState(space string) error {
	return os.RemoveAll(s.moduleKeptStateDir(space))
}
