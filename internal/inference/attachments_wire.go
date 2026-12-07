// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type openAIImageURL struct {
	URL string `json:"url"`
}

type openAIContentPart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	ImageURL   *openAIImageURL `json:"image_url,omitempty"`
	attachment *Attachment
}

func (m openAIWireMessage) MarshalJSON() ([]byte, error) {
	var content interface{} = m.Content
	if len(m.Parts) != 0 {
		for _, part := range m.Parts {
			if part.Type == "image_url" && part.ImageURL == nil {
				return nil, fmt.Errorf("unresolved image attachment")
			}
		}
		content = m.Parts
	}
	return json.Marshal(struct {
		Role    string      `json:"role"`
		Content interface{} `json:"content"`
	}{m.Role, content})
}

func openAIMessageParts(content string, attachments []Attachment) []openAIContentPart {
	parts := make([]openAIContentPart, 0, len(attachments)+1)
	if content != "" {
		parts = append(parts, openAIContentPart{Type: "text", Text: content})
	}
	for _, attachment := range attachments {
		attachment := attachment
		parts = append(parts, openAIContentPart{Type: "image_url", attachment: &attachment})
	}
	return parts
}

func prepareOpenAIImages(ctx context.Context, messages []openAIWireMessage) error {
	for i := range messages {
		for j := range messages[i].Parts {
			part := &messages[i].Parts[j]
			if part.attachment == nil {
				continue
			}
			encoded, err := attachmentBase64(ctx, *part.attachment)
			if err != nil {
				return err
			}
			part.ImageURL = &openAIImageURL{URL: "data:" + part.attachment.MediaType + ";base64," + encoded}
		}
	}
	return nil
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// Some upstream validation errors echo their image input. Preserve the error
// identity/status and text, but replace echoed image bytes before the caller
// can archive the failure. Match partial prefixes too: HTTP diagnostics may
// already have been bounded in length by the common error parser.
func redactImageFailure(err error, body []byte, attachments []Attachment) error {
	if err == nil || len(body) == 0 || len(attachments) == 0 {
		return err
	}
	var failure *providerFailure
	if !errors.As(err, &failure) {
		return err
	}
	var payload struct {
		Messages []struct {
			Images  []string        `json:"images"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return err
	}
	var encodings []string
	for _, message := range payload.Messages {
		encodings = append(encodings, message.Images...)
		var parts []struct {
			ImageURL *openAIImageURL       `json:"image_url"`
			Source   *anthropicImageSource `json:"source"`
		}
		if json.Unmarshal(message.Content, &parts) == nil {
			for _, part := range parts {
				if part.ImageURL != nil {
					_, encoded, ok := strings.Cut(part.ImageURL.URL, ";base64,")
					if ok {
						encodings = append(encodings, encoded)
					}
				}
				if part.Source != nil {
					encodings = append(encodings, part.Source.Data)
				}
			}
		}
	}
	safe := *failure
	for i, encoded := range encodings {
		if i >= len(attachments) || len(encoded) < 32 {
			continue
		}
		reference := "[attachment:" + attachments[i].ID + ";sha256=" + attachments[i].SHA256 + "]"
		safe.message = strings.ReplaceAll(safe.message, encoded, reference)
	}
	for _, encoded := range encodings {
		if len(encoded) < 32 {
			continue
		}
		for {
			start := strings.Index(safe.message, encoded[:32])
			if start < 0 {
				break
			}
			length := 32
			for start+length < len(safe.message) && isBase64Byte(safe.message[start+length]) {
				length++
			}
			// A truncated prefix can be shared by several images of the same
			// format; don't attribute it to a particular manifest.
			safe.message = safe.message[:start] + "[image data omitted]" + safe.message[start+length:]
		}
	}
	return &safe
}

func isBase64Byte(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}

// Preserve the applied request's structure, replacing only known image payload
// fields with immutable manifest references. Raw bytes/base64 and private host
// paths never enter archives. Missing/misaligned fields fail before dispatch.
func (r *dispatchRecorder) recordHTTPAttachmentDispatch(req *http.Request, body []byte, capacity *CallCapacity, attachments []Attachment) error {
	if len(attachments) == 0 {
		return r.recordHTTPDispatch(req, body, capacity)
	}
	r.setCallCapacity(capacity)
	if r.getDispatchSink() == nil {
		return nil
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err != nil {
		return &dispatchRecordError{err}
	}
	index := 0
	reference := func() (string, error) {
		if index >= len(attachments) {
			return "", fmt.Errorf("image dispatch manifest mismatch")
		}
		attachment := attachments[index]
		index++
		return "attachment:" + attachment.ID + ";sha256=" + attachment.SHA256, nil
	}
	messages, _ := payload["messages"].([]interface{})
	for _, rawMessage := range messages {
		message, _ := rawMessage.(map[string]interface{})
		if images, ok := message["images"].([]interface{}); ok {
			for i := range images {
				ref, err := reference()
				if err != nil {
					return &dispatchRecordError{err}
				}
				images[i] = ref
			}
		}
		parts, _ := message["content"].([]interface{})
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]interface{})
			switch part["type"] {
			case "image_url":
				image, _ := part["image_url"].(map[string]interface{})
				if image == nil {
					return &dispatchRecordError{fmt.Errorf("invalid image dispatch")}
				}
				ref, err := reference()
				if err != nil {
					return &dispatchRecordError{err}
				}
				image["url"] = ref
			case "image":
				source, _ := part["source"].(map[string]interface{})
				if source == nil || source["type"] != "base64" {
					return &dispatchRecordError{fmt.Errorf("invalid image dispatch")}
				}
				ref, err := reference()
				if err != nil {
					return &dispatchRecordError{err}
				}
				source["data"] = ref
			}
		}
	}
	if index != len(attachments) {
		return &dispatchRecordError{fmt.Errorf("image dispatch manifest mismatch")}
	}
	safeBody, err := json.Marshal(payload)
	if err != nil {
		return &dispatchRecordError{err}
	}
	safeURL := *req.URL
	safeURL.User, safeURL.RawQuery, safeURL.Fragment = nil, "", ""
	safeURL.ForceQuery = false
	return recordDispatchWithCapacity(req.Context(), r.getDispatchSink(), "http", struct {
		Method      string       `json:"method"`
		URL         string       `json:"url"`
		Body        string       `json:"body"`
		Attachments []Attachment `json:"attachments"`
	}{req.Method, safeURL.String(), string(safeBody), attachments}, capacity)
}
