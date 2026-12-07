// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Pins are durable even for stopped applications. Unknown install outcomes
// retain both sets; only a confirmed commit/rollback may retire a runtime.
func (s *Server) prepareModuleRuntimeLeases(name string, ids []string) (func(bool, error) error, error) {
	manager, err := s.developmentStackManager()
	if err != nil {
		return nil, err
	}
	owner := "module:" + name
	previous := manager.RuntimeEnvironments(owner)
	if err := manager.RetainRuntimeEnvironments(owner, ids, true); err != nil {
		return nil, err
	}
	return func(committed bool, cause error) error {
		if committed {
			return manager.RetainRuntimeEnvironments(owner, ids, false)
		}
		var mutation *installMutationError
		if errors.As(cause, &mutation) && mutation.MayHaveExecuted {
			return nil
		}
		return manager.RetainRuntimeEnvironments(owner, previous, false)
	}, nil
}

func (s *Server) hasRuntimeEnvironmentStore() bool {
	if s.securityDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.securityDir, "development-environments"))
	return !os.IsNotExist(err)
}

func (s *Server) releaseModuleRuntimeLeases(name string) error {
	// Old installations without a stack store have no runtime references.
	if s.securityDir == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(s.securityDir, "development-environments")); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	manager, err := s.developmentStackManager()
	if err != nil {
		return err
	}
	if err := manager.RetainRuntimeEnvironments("module:"+name, nil, false); err != nil {
		return fmt.Errorf("release installed runtime references: %w", err)
	}
	return nil
}
