// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package installer

import "github.com/quardexus/multidex/internal/qdex"

// ValidateContainerModuleAPI refuses an unsupported backend-to-host callback
// before build/install effects. Frontend frame SDK remains browser-mediated;
// inbound HTTP tools use the module's loopback-published ingress as usual.
func ValidateContainerModuleAPI(m *Manifest, target string) error {
	if !qdex.ContainerTarget(target) || m == nil || m.API == nil || m.API.Current() == nil {
		return nil
	}
	declaration := m.API.Current()
	if declaration.Transport == "http" && (len(declaration.Uses) > 0 || len(declaration.Events) > 0) {
		return &AdmissionError{Code: "container_host_bus_unsupported", Detail: "Backend host-bus calls/events require a scoped container callback bridge, which this host does not provide. Use the browser frame SDK or a native target; no host-wide API is exposed."}
	}
	return nil
}
