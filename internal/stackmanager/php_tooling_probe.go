// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package stackmanager

import (
	"encoding/json"
	"fmt"
)

// Composer must use the selected PHP's TLS and ZIP support, never an ambient
// unzip executable. This query does not install or change PHP extensions.
func PHPComposerCapabilityArguments(e Environment) ([]string, error) {
	args, err := PHPComposerArguments(e)
	if err != nil {
		return nil, err
	}
	return append(args, "-r", `echo json_encode(["openssl" => extension_loaded("openssl"), "zip" => class_exists("ZipArchive")]);`), nil
}

func ValidatePHPComposerCapabilities(raw []byte) error {
	var capabilities struct {
		OpenSSL bool `json:"openssl"`
		Zip     bool `json:"zip"`
	}
	if len(raw) > 4096 || json.Unmarshal(raw, &capabilities) != nil {
		return &Failure{Code: "php_extensions_required", Message: "The selected PHP could not report its OpenSSL and ZipArchive capabilities."}
	}
	if !capabilities.OpenSSL || !capabilities.Zip {
		return &Failure{Code: "php_extensions_required", Message: fmt.Sprintf("Composer requires OpenSSL and ZipArchive in the selected PHP (openssl=%t, zip=%t). Enable the missing PHP extensions through its existing installation and scan it again; Multidex will not modify the system runtime.", capabilities.OpenSSL, capabilities.Zip)}
	}
	return nil
}
