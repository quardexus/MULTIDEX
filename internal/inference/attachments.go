// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const maxInferenceAttachmentBytes int64 = 16 << 20

// AttachmentValidator checks route support without reading files or generating.
// Missing discovery metadata is unknown, never evidence that an image may be
// dropped. HTTP adapters submit an actual image and preserve any upstream error.
type AttachmentValidator interface {
	ValidateAttachments(context.Context, []Attachment) error
}

func (r *Registry) ValidateAttachments(ctx context.Context, providerID, model string, attachments []Attachment) error {
	if err := ctx.Err(); err != nil || len(attachments) == 0 {
		return err
	}
	if strings.HasPrefix(providerID, "builtin:") {
		return unsupportedAttachments("Bonsai", "the built-in model is text-only")
	}
	provider, err := r.Resolve(ctx, providerID, model)
	if err != nil {
		return err
	}
	return validateProviderAttachments(ctx, providerID, provider, attachments)
}

func validateProviderAttachments(ctx context.Context, providerID string, provider ChatProvider, attachments []Attachment) error {
	if err := ctx.Err(); err != nil || len(attachments) == 0 {
		return err
	}
	if strings.HasPrefix(providerID, "builtin:") {
		return unsupportedAttachments("Bonsai", "the built-in model is text-only")
	}
	if validator, ok := provider.(AttachmentValidator); ok {
		return validator.ValidateAttachments(ctx, attachments)
	}
	return unsupportedAttachments(provider.Label(), "this transport has no attachment input")
}

func unsupportedAttachments(provider, reason string) error {
	return fmt.Errorf("attachments_unsupported: %s: %s", provider, reason)
}

func messageAttachments(messages []Message) []Attachment {
	var result []Attachment
	for _, message := range messages {
		result = append(result, message.Attachments...)
	}
	return result
}

func validateImageManifests(attachments []Attachment) error {
	for _, attachment := range attachments {
		switch attachment.MediaType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
		default:
			return unsupportedAttachments("selected image transport", fmt.Sprintf("media type %q is unsupported", attachment.MediaType))
		}
		if err := validateAttachmentManifest(attachment); err != nil {
			return err
		}
	}
	return nil
}

func validateAttachmentManifest(attachment Attachment) error {
	digest, err := hex.DecodeString(attachment.SHA256)
	if attachment.ID == "" || attachment.Name == "" || attachment.Bytes < 0 || attachment.Bytes > maxInferenceAttachmentBytes ||
		err != nil || len(digest) != sha256.Size || attachment.SHA256 != strings.ToLower(attachment.SHA256) {
		return fmt.Errorf("invalid attachment manifest")
	}
	return nil
}

func (p *cliProvider) ValidateAttachments(ctx context.Context, attachments []Attachment) error {
	for _, attachment := range attachments {
		if err := validateAttachmentManifest(attachment); err != nil {
			return err
		}
	}
	// The session owner materializes verified private workspace files and names
	// them explicitly in CLI input. CLI model vision remains native-agent policy.
	return ctx.Err()
}

func (p *hostedChatProvider) ValidateAttachments(ctx context.Context, attachments []Attachment) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(attachments) != 0 {
		return unsupportedAttachments("Bonsai", "the built-in model is text-only")
	}
	return nil
}

func (p *openAIProvider) ValidateAttachments(ctx context.Context, attachments []Attachment) error {
	if err := ctx.Err(); err != nil || len(attachments) == 0 {
		return err
	}
	if strings.HasPrefix(p.cfg.ID, "builtin:") {
		return unsupportedAttachments("Bonsai", "the built-in model is text-only")
	}
	if err := validateImageManifests(attachments); err != nil {
		return err
	}
	var supported *bool
	if openAIEffortDialect(p.cfg.BaseURL) == "openrouter" {
		raw, _ := p.imageMetadata.read(ctx, p.cfg, "openrouter")
		supported = openRouterImageSupport(raw, p.cfg.Model)
	} else {
		metadata, _, _ := p.lmStudioMetadata(ctx)
		supported = metadata.SupportsVision
	}
	return validateImageSupport(ctx, p.Label(), supported)
}

func (p *ollamaProvider) ValidateAttachments(ctx context.Context, attachments []Attachment) error {
	if err := ctx.Err(); err != nil || len(attachments) == 0 {
		return err
	}
	if err := validateImageManifests(attachments); err != nil {
		return err
	}
	raw, _ := p.imageMetadata.read(ctx, p.cfg, "ollama")
	return validateImageSupport(ctx, p.Label(), ollamaImageSupport(raw))
}

func (p *anthropicProvider) ValidateAttachments(ctx context.Context, attachments []Attachment) error {
	if err := ctx.Err(); err != nil || len(attachments) == 0 {
		return err
	}
	if err := validateImageManifests(attachments); err != nil {
		return err
	}
	raw, _ := p.imageMetadata.read(ctx, p.cfg, "anthropic")
	return validateImageSupport(ctx, p.Label(), anthropicImageSupport(raw))
}

func validateImageSupport(ctx context.Context, label string, supported *bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if supported != nil && !*supported {
		return unsupportedAttachments(label, "the selected model reports no image input support")
	}
	return nil
}

func ollamaImageSupport(raw []byte) *bool {
	var response struct {
		Capabilities *[]string `json:"capabilities"`
	}
	if json.Unmarshal(raw, &response) != nil || response.Capabilities == nil {
		return nil
	}
	supported := effortIn("vision", (*response.Capabilities)...)
	return &supported
}

func openRouterImageSupport(raw []byte, model string) *bool {
	var response struct {
		Data []struct {
			ID           string `json:"id"`
			Architecture struct {
				InputModalities *[]string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return nil
	}
	matches := 0
	var supported *bool
	for _, modelInfo := range response.Data {
		if modelInfo.ID != model {
			continue
		}
		matches++
		if modelInfo.Architecture.InputModalities != nil {
			value := effortIn("image", (*modelInfo.Architecture.InputModalities)...)
			supported = &value
		}
	}
	if matches != 1 {
		return nil
	}
	return supported
}

func anthropicImageSupport(raw []byte) *bool {
	var response struct {
		ID           string `json:"id"`
		Type         string `json:"type"`
		Capabilities struct {
			ImageInput struct {
				Supported *bool `json:"supported"`
			} `json:"image_input"`
		} `json:"capabilities"`
	}
	// The single-model endpoint resolves aliases, so its returned ID need not
	// equal the requested alias. Absent/foreign response shapes remain unknown.
	if json.Unmarshal(raw, &response) != nil || response.ID == "" || response.Type != "model" {
		return nil
	}
	return response.Capabilities.ImageInput.Supported
}

func attachmentBase64(ctx context.Context, attachment Attachment) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateImageManifests([]Attachment{attachment}); err != nil {
		return "", err
	}
	file, err := os.Open(attachment.Path)
	if err != nil {
		return "", fmt.Errorf("read attachment %q: artifact unavailable", attachment.ID)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != attachment.Bytes {
		return "", fmt.Errorf("read attachment %q: artifact size changed", attachment.ID)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxInferenceAttachmentBytes+1))
	if err != nil {
		return "", fmt.Errorf("read attachment %q: artifact unavailable", attachment.ID)
	}
	digest := sha256.Sum256(data)
	if int64(len(data)) != attachment.Bytes || hex.EncodeToString(digest[:]) != attachment.SHA256 {
		return "", fmt.Errorf("read attachment %q: artifact does not match its immutable manifest", attachment.ID)
	}
	if detected := http.DetectContentType(data); detected != attachment.MediaType {
		return "", fmt.Errorf("read attachment %q: image bytes do not match media type", attachment.ID)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(data), nil
}
