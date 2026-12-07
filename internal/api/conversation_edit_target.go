// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

type conversationEditTargetRequest struct {
	App     string `json:"app"`
	Version string `json:"version"`
	Channel string `json:"channel,omitempty"`
}
