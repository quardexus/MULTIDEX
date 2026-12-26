// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// The "Transfer secrets" file: a password-protected
// file that carries the secrets which never travel with a copied installation
// to another computer: provider keys and headers, the secret environment
// variables of modules, and the publisher key while the publisher is local.
// Never the Quardexus ID session, never the node key.
//
// Format multidex-secrets-transfer-v1 is one JSON object:
//
//	{
//	  "format": "multidex-secrets-transfer-v1",
//	  "created_at": "2026-11-26T12:00:00Z",
//	  "kdf": {"name": "argon2id", "version": 19, "memory_kib": 65536,
//	          "iterations": 3, "parallelism": 1, "salt": "<base64, 16 bytes>"},
//	  "cipher": {"name": "aes-256-gcm", "nonce": "<base64, 12 bytes>"},
//	  "contents": {"provider_keys": 5, "publisher_key": true},
//	  "ciphertext": "<base64>"
//	}
//
// The open part says only the format, the parameters, the date and the counts;
// no names or addresses. key = Argon2id(password, salt, t=3, m=64 MiB, p=1,
// 32 bytes), where password is the UTF-8 of its NFC form; ciphertext =
// AES-256-GCM(key, nonce, payload, aad) with aad = format || 0x00 ||
// the compact JSON of every field above except "ciphertext", in that order.
// The payload is JSON: {"format", "created_at", "providers": [...],
// "publisher_key": {"pem", "fingerprint"}}. The published vector lives in
// testdata/secrets-transfer-v1-vector.json and is checked by Go (x/crypto) and
// by Node (OpenSSL) independently.
//
// A file with variables of modules is multidex-secrets-transfer-v2, so that an
// older Multidex says it is too new: "contents" ends with "module_secrets": 3
// and the payload has "modules": [{"module", "env": {...}}]. The rest is as in v1.

const (
	secretTransferFormat     = "multidex-secrets-transfer-v1"
	secretTransferFormatV2   = "multidex-secrets-transfer-v2"
	secretTransferKDF        = "argon2id"
	secretTransferCipher     = "aes-256-gcm"
	transferArgonMemoryKiB   = 64 * 1024
	transferArgonIterations  = 3
	transferArgonParallelism = 1
	transferSaltBytes        = 16
	transferNonceBytes       = 12
	transferKeyBytes         = 32
	// TransferMinPasswordRunes is the shortest password a transfer file takes.
	transferMinPasswordRunes = 10
	transferMaxPasswordBytes = 1024
	maxTransferFileBytes     = 4 << 20
	maxTransferPayloadBytes  = 3 << 20
	transferFileExtension    = ".mdxsecrets"
)

// Transfer errors carry a code the interface says in the user's language.
type transferError struct {
	code string
	text string
}

func (e *transferError) Error() string { return e.text }

var (
	errTransferPasswordShort = &transferError{code: "password_too_short", text: "the password must be at least 10 characters long"}
	errTransferPasswordLong  = &transferError{code: "password_too_long", text: "the password is too long"}
	errTransferWrongPassword = &transferError{code: "wrong_password", text: "the password is wrong or the file was changed; nothing was changed"}
	errTransferDamaged       = &transferError{code: "damaged_file", text: "this is not a readable Multidex secrets transfer file; nothing was changed"}
	errTransferUnsupported   = &transferError{code: "unsupported_file", text: "this transfer file was made by a newer Multidex or with other parameters; nothing was changed"}
)

// transferErrorCode returns the code of a transfer error, or "".
func transferErrorCode(err error) string {
	var typed *transferError
	if errors.As(err, &typed) {
		return typed.code
	}
	return ""
}

type transferKDF struct {
	Name        string `json:"name"`
	Version     int    `json:"version"`
	MemoryKiB   uint32 `json:"memory_kib"`
	Iterations  uint32 `json:"iterations"`
	Parallelism uint8  `json:"parallelism"`
	Salt        string `json:"salt"`
}

type transferCipher struct {
	Name  string `json:"name"`
	Nonce string `json:"nonce"`
}

// transferContents is what the open part says about the payload.
type transferContents struct {
	ProviderKeys  int  `json:"provider_keys"`
	PublisherKey  bool `json:"publisher_key"`
	ModuleSecrets int  `json:"module_secrets,omitempty"`
}

// transferHeader is the open part of a transfer file, in its fixed order.
type transferHeader struct {
	Format    string           `json:"format"`
	CreatedAt string           `json:"created_at"`
	KDF       transferKDF      `json:"kdf"`
	Cipher    transferCipher   `json:"cipher"`
	Contents  transferContents `json:"contents"`
}

type transferFile struct {
	Format     string           `json:"format"`
	CreatedAt  string           `json:"created_at"`
	KDF        transferKDF      `json:"kdf"`
	Cipher     transferCipher   `json:"cipher"`
	Contents   transferContents `json:"contents"`
	Ciphertext string           `json:"ciphertext"`
}

func (f transferFile) header() transferHeader {
	return transferHeader{Format: f.Format, CreatedAt: f.CreatedAt, KDF: f.KDF, Cipher: f.Cipher, Contents: f.Contents}
}

// transferProvider is one provider in the payload; its fields are part of the
// format and never follow a later ProviderConfig silently.
type transferProvider struct {
	ID             string            `json:"id"`
	Type           string            `json:"type"`
	Name           string            `json:"name"`
	BaseURL        string            `json:"base_url,omitempty"`
	Model          string            `json:"model,omitempty"`
	MaxTokens      int               `json:"max_tokens,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	APIKey         string            `json:"api_key,omitempty"`
	ExtraHeaders   map[string]string `json:"extra_headers,omitempty"`
}

type transferPublisherKey struct {
	PEM         string `json:"pem"`
	Fingerprint string `json:"fingerprint"`
}

// transferPayload is the encrypted content.
type transferPayload struct {
	Format       string                `json:"format"`
	CreatedAt    string                `json:"created_at"`
	Providers    []transferProvider    `json:"providers"`
	PublisherKey *transferPublisherKey `json:"publisher_key,omitempty"`
	Modules      []transferModule      `json:"modules,omitempty"`
}

func (p transferPayload) contents() transferContents {
	contents := transferContents{ProviderKeys: len(p.Providers), PublisherKey: p.PublisherKey != nil}
	for _, module := range p.Modules {
		contents.ModuleSecrets += len(module.Env)
	}
	return contents
}

func (p transferPayload) format() string {
	if len(p.Modules) > 0 {
		return secretTransferFormatV2
	}
	return secretTransferFormat
}

// normalizeTransferPassword returns the bytes the key is derived from: the
// UTF-8 of the NFC form, so the same password typed on another system with a
// differently composed accent gives the same key. At least 10 characters.
func normalizeTransferPassword(password string) ([]byte, error) {
	if !utf8.ValidString(password) {
		return nil, errTransferPasswordShort
	}
	normalized := norm.NFC.String(password)
	if len(normalized) > transferMaxPasswordBytes {
		return nil, errTransferPasswordLong
	}
	if utf8.RuneCountInString(normalized) < transferMinPasswordRunes {
		return nil, errTransferPasswordShort
	}
	return []byte(normalized), nil
}

// transferKDFSlot lets one key derivation (64 MiB) run at a time.
var transferKDFSlot = make(chan struct{}, 1)

func deriveTransferKey(ctx context.Context, password, salt []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case transferKDFSlot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-transferKDFSlot }()
	return argon2.IDKey(password, salt, transferArgonIterations, transferArgonMemoryKiB, transferArgonParallelism, transferKeyBytes), nil
}

// transferAAD binds every open field to the ciphertext.
func transferAAD(header transferHeader) ([]byte, error) {
	encoded, err := json.Marshal(header)
	if err != nil {
		return nil, err
	}
	return append([]byte(header.Format+"\x00"), encoded...), nil
}

// encodeSecretTransfer seals payload under password. random supplies the salt
// and the nonce (crypto/rand in the product, fixed bytes for the vector).
func encodeSecretTransfer(ctx context.Context, password string, payload transferPayload, now time.Time, random io.Reader) ([]byte, transferHeader, error) {
	passwordBytes, err := normalizeTransferPassword(password)
	if err != nil {
		return nil, transferHeader{}, err
	}
	defer wipe(passwordBytes)
	if random == nil {
		random = rand.Reader
	}
	salt := make([]byte, transferSaltBytes)
	nonce := make([]byte, transferNonceBytes)
	if _, err := io.ReadFull(random, salt); err != nil {
		return nil, transferHeader{}, fmt.Errorf("read a random salt: %w", err)
	}
	if _, err := io.ReadFull(random, nonce); err != nil {
		return nil, transferHeader{}, fmt.Errorf("read a random nonce: %w", err)
	}
	created := now.UTC().Format(time.RFC3339)
	payload.Format, payload.CreatedAt = payload.format(), created
	if payload.Providers == nil {
		payload.Providers = []transferProvider{}
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return nil, transferHeader{}, err
	}
	defer wipe(plain)
	if len(plain) > maxTransferPayloadBytes {
		return nil, transferHeader{}, fmt.Errorf("the secrets exceed %d bytes", maxTransferPayloadBytes)
	}
	header := transferHeader{
		Format: payload.Format, CreatedAt: created,
		KDF: transferKDF{Name: secretTransferKDF, Version: argon2.Version, MemoryKiB: transferArgonMemoryKiB,
			Iterations: transferArgonIterations, Parallelism: transferArgonParallelism, Salt: base64.StdEncoding.EncodeToString(salt)},
		Cipher:   transferCipher{Name: secretTransferCipher, Nonce: base64.StdEncoding.EncodeToString(nonce)},
		Contents: payload.contents(),
	}
	aad, err := transferAAD(header)
	if err != nil {
		return nil, transferHeader{}, err
	}
	key, err := deriveTransferKey(ctx, passwordBytes, salt)
	if err != nil {
		return nil, transferHeader{}, err
	}
	defer wipe(key)
	aead, err := newTransferAEAD(key)
	if err != nil {
		return nil, transferHeader{}, err
	}
	sealed := aead.Seal(nil, nonce, plain, aad)
	file := transferFile{Format: header.Format, CreatedAt: header.CreatedAt, KDF: header.KDF, Cipher: header.Cipher,
		Contents: header.Contents, Ciphertext: base64.StdEncoding.EncodeToString(sealed)}
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return nil, transferHeader{}, err
	}
	return append(raw, '\n'), header, nil
}

// inspectSecretTransfer reads and checks the open part without the password:
// a file that is not a transfer file, is damaged or truncated, or names other
// parameters is refused before any key is derived.
func inspectSecretTransfer(raw []byte) (transferFile, []byte, []byte, []byte, error) {
	if len(raw) == 0 || len(raw) > maxTransferFileBytes {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	var format string
	if json.Unmarshal(probe["format"], &format) != nil || !strings.HasPrefix(format, "multidex-secrets-transfer-") {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	if format != secretTransferFormat && format != secretTransferFormatV2 {
		return transferFile{}, nil, nil, nil, errTransferUnsupported
	}
	var file transferFile
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&file); err != nil {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	if file.KDF.Name != secretTransferKDF || file.Cipher.Name != secretTransferCipher {
		return transferFile{}, nil, nil, nil, errTransferUnsupported
	}
	if file.KDF.Version != argon2.Version || file.KDF.MemoryKiB != transferArgonMemoryKiB ||
		file.KDF.Iterations != transferArgonIterations || file.KDF.Parallelism != transferArgonParallelism {
		// Other costs are refused rather than run: a file must not make this
		// computer spend gigabytes or minutes on one guess.
		return transferFile{}, nil, nil, nil, errTransferUnsupported
	}
	if _, err := time.Parse(time.RFC3339, file.CreatedAt); err != nil {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	if file.Contents.ProviderKeys < 0 || file.Contents.ProviderKeys > 256 || file.Contents.ModuleSecrets < 0 {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	salt, saltErr := base64.StdEncoding.Strict().DecodeString(file.KDF.Salt)
	nonce, nonceErr := base64.StdEncoding.Strict().DecodeString(file.Cipher.Nonce)
	sealed, sealedErr := base64.StdEncoding.Strict().DecodeString(file.Ciphertext)
	if saltErr != nil || nonceErr != nil || sealedErr != nil || len(salt) != transferSaltBytes || len(nonce) != transferNonceBytes ||
		len(sealed) < 16 || len(sealed) > maxTransferPayloadBytes+16 {
		return transferFile{}, nil, nil, nil, errTransferDamaged
	}
	return file, salt, nonce, sealed, nil
}

// decodeSecretTransfer opens a transfer file. A wrong password and any change
// to the file are the same error: nothing tells them apart, by design.
func decodeSecretTransfer(ctx context.Context, raw []byte, password string) (transferPayload, transferHeader, error) {
	file, salt, nonce, sealed, err := inspectSecretTransfer(raw)
	if err != nil {
		return transferPayload{}, transferHeader{}, err
	}
	passwordBytes, err := normalizeTransferPassword(password)
	if err != nil {
		// A file is only ever made with a valid password.
		if errors.Is(err, errTransferPasswordLong) {
			return transferPayload{}, transferHeader{}, err
		}
		return transferPayload{}, transferHeader{}, errTransferWrongPassword
	}
	defer wipe(passwordBytes)
	header := file.header()
	aad, err := transferAAD(header)
	if err != nil {
		return transferPayload{}, transferHeader{}, errTransferDamaged
	}
	key, err := deriveTransferKey(ctx, passwordBytes, salt)
	if err != nil {
		return transferPayload{}, transferHeader{}, err
	}
	defer wipe(key)
	aead, err := newTransferAEAD(key)
	if err != nil {
		return transferPayload{}, transferHeader{}, err
	}
	plain, err := aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return transferPayload{}, transferHeader{}, errTransferWrongPassword
	}
	defer wipe(plain)
	var payload transferPayload
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return transferPayload{}, transferHeader{}, errTransferDamaged
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return transferPayload{}, transferHeader{}, errTransferDamaged
	}
	// The open part is authenticated; it must also describe the payload.
	if payload.Format != header.Format || payload.format() != header.Format || payload.CreatedAt != header.CreatedAt || payload.contents() != header.Contents {
		return transferPayload{}, transferHeader{}, errTransferDamaged
	}
	if payload.PublisherKey != nil && strings.TrimSpace(payload.PublisherKey.PEM) == "" {
		return transferPayload{}, transferHeader{}, errTransferDamaged
	}
	return payload, header, nil
}

func newTransferAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// wipe overwrites a buffer that held a password, key or plaintext secret.
func wipe(buffer []byte) {
	for i := range buffer {
		buffer[i] = 0
	}
}

// transferFileName is the suggested name of a new transfer file.
func transferFileName(now time.Time) string {
	return "multidex-secrets-" + now.UTC().Format("2006-01-02") + transferFileExtension
}
