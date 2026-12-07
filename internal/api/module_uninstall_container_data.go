// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"errors"

	dexussrv "github.com/quardexus/dexus/server"
)

type moduleDataErasureError struct {
	Code, Message string
	Cause         error
}

func (e *moduleDataErasureError) Error() string { return e.Message }
func (e *moduleDataErasureError) Unwrap() error { return e.Cause }

// Docker volumes live outside moduleDataDir. Until an explicit, journaled
// erasure operation exists, deleting only local files must not report that the
// requested module data was removed. This preflight is before frame revocation,
// Stop, registry changes or uninstall-marker writes.
func (s *Server) validateModuleDataErasure(name string, cfg *dexussrv.ModuleConfig) error {
	return validateModuleDataErasureState(cfg, func() (bool, error) {
		return s.dexus.ModuleContainerDataPending(name)
	})
}

func validateModuleDataErasureState(cfg *dexussrv.ModuleConfig, retained func() (bool, error)) error {
	refuse := func() error {
		return &moduleDataErasureError{
			Code:    "container_data_deletion_unsupported",
			Message: "Container data volumes are retained. Deleting this module's container data is not supported yet; uncheck data deletion to uninstall while keeping the data.",
		}
	}
	if cfg != nil && cfg.RuntimePolicy != nil && cfg.RuntimePolicy.Container != nil && cfg.RuntimePolicy.Container.DataPath != "" {
		return refuse()
	}
	if retained == nil {
		return &moduleDataErasureError{Code: "container_data_state_unknown", Message: "Retained container data could not be verified. Module removal was refused.", Cause: errors.New("container data inspection unavailable")}
	}
	pending, err := retained()
	if err != nil {
		return &moduleDataErasureError{Code: "container_data_state_unknown", Message: "Retained container data could not be verified. Module removal was refused.", Cause: err}
	}
	if pending {
		return refuse()
	}
	return nil
}
