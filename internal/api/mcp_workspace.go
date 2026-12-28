// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/agent"
	"github.com/quardexus/multidex/internal/securematerial"
)

func (s *Server) mcpWorkspaceCall(session *mcpSession, credential string) agent.ToolReceipt {
	if session != nil && session.Modern {
		resumed := credential != "" || session.WorkspaceCredential != ""
		if credential == "" {
			credential = session.WorkspaceCredential
		}
		owner, secret, err := s.openMCPWorkspace(credential)
		if err != nil || owner == "" {
			return agentToolFailure("invalid_workspace", "Protected storage or the private workspace credential is unavailable")
		}
		return agentToolResult(map[string]interface{}{"resume_credential": secret, "development_available": true, "resumed": resumed, "scope": "request", "next": "Pass workspace_credential to each development wrapper call, or params._meta mdx/workspace_id to each native alias request."})
	}
	if session == nil || session.Workspace == "" || session.WorkspaceCredential == "" {
		return agentToolFailure("workspace_required", "Protected development storage and an initialized workspace are required")
	}
	resumed := credential != ""
	selected := session
	if resumed {
		owner, secret, err := s.openMCPWorkspace(credential)
		if err != nil {
			return agentToolFailure("invalid_workspace", "The private workspace resume credential was not accepted")
		}
		s.mcpMu.Lock()
		if s.mcpSessions[session.ID] != session {
			s.mcpMu.Unlock()
			return agentToolFailure("session_changed", "The connection workspace changed or expired; inspect its current workspace before continuing")
		}
		// Accepted operations retain their immutable old scope. Replacing the
		// session pointer prevents a concurrent resume from retargeting them.
		copy := *session
		copy.Workspace, copy.WorkspaceCredential = owner, secret
		s.mcpSessions[session.ID] = &copy
		selected = &copy
		s.mcpMu.Unlock()
	}
	return agentToolResult(map[string]interface{}{"resume_credential": selected.WorkspaceCredential, "development_available": true, "resumed": resumed})
}

// A client name is descriptive, never an artifact owner. The generated resume
// credential is a bearer secret; only its SHA-256 is retained on disk/receipts.
func (s *Server) openMCPWorkspace(resume string) (string, string, error) {
	if s.securityDir == "" {
		if resume != "" {
			return "", "", errors.New("development storage unavailable")
		}
		return "", "", nil
	}
	fresh := resume == ""
	if fresh {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", "", err
		}
		resume = base64.RawURLEncoding.EncodeToString(raw)
	}
	raw, err := base64.RawURLEncoding.DecodeString(resume)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != resume {
		return "", "", errors.New("invalid workspace credential")
	}
	hash := sha256.Sum256(raw)
	owner := hex.EncodeToString(hash[:])
	dir := filepath.Join(s.securityDir, "mcp-workspaces")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", errors.New("invalid workspace directory")
	}
	path := filepath.Join(dir, owner+".json")
	if fresh {
		s.mcpWorkspaceCreateMu.Lock()
		defer s.mcpWorkspaceCreateMu.Unlock()
		if err := checkMCPRecordCapacity(dir, mcpWorkspaceLimit); err != nil {
			return "", "", err
		}
		record, _ := json.Marshal(map[string]interface{}{"format": "mdx.mcp.workspace/1", "owner": owner, "created_at": time.Now().UTC()})
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			return "", "", errors.New("workspace already exists")
		}
		if err = securematerial.AtomicWrite(path, record, 4096); err != nil {
			return "", "", err
		}
	} else {
		info, err = os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
			return "", "", errors.New("workspace not found")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", "", err
		}
		var record struct{ Format, Owner string }
		if json.Unmarshal(data, &record) != nil || record.Format != "mdx.mcp.workspace/1" || record.Owner != owner {
			return "", "", errors.New("invalid workspace record")
		}
		now := time.Now() // a workspace in use is never swept
		_ = os.Chtimes(path, now, now)
	}
	return owner, resume, nil
}

// Called with mcpMu held. Done is separate from Events: concurrent notification
// producers never send on a closed event channel.
func closeMCPSession(session *mcpSession) {
	if session != nil && session.Done != nil {
		select {
		case <-session.Done:
		default:
			close(session.Done)
		}
	}
}

func (s *Server) closeMCPSessions() {
	s.mcpMu.Lock()
	modern := s.mcpModern
	s.mcpModern = nil
	for id, session := range s.mcpSessions {
		closeMCPSession(session)
		delete(s.mcpSessions, id)
	}
	s.mcpMu.Unlock()
	if modern != nil {
		modern.cancel()
	}
}

// Credentials are authority, never clientInfo. A wrapper credential selects an
// immutable request scope and is removed before native arguments are journaled.
// The legacy session's default workspace is not modified by this override.
func (s *Server) mcpCallWorkspace(session *mcpSession, name string, args, meta map[string]interface{}) (*mcpSession, *agent.ToolError) {
	credential, supplied := meta["mdx/workspace_id"]
	if name == "development__call" || name == "development__status" || name == "development__wait" || name == "development__cancel" || name == "development__list" {
		if argument, exists := args["workspace_credential"]; exists {
			fromMeta, metaOK := credential.(string)
			fromArgument, argOK := argument.(string)
			if !argOK || supplied && (!metaOK || fromMeta != fromArgument) {
				return nil, &agent.ToolError{Code: "invalid_workspace", Message: "Conflicting private workspace credentials"}
			}
			credential, supplied = argument, true
			delete(args, "workspace_credential")
		}
	}
	if !supplied {
		return session, nil
	}
	secret, ok := credential.(string)
	if !ok || secret == "" {
		return nil, &agent.ToolError{Code: "invalid_workspace", Message: "A private workspace credential must be a nonempty string"}
	}
	owner, secret, err := s.openMCPWorkspace(secret)
	if err != nil {
		return nil, &agent.ToolError{Code: "invalid_workspace", Message: "The private workspace credential was not accepted"}
	}
	selected := mcpSession{Modern: true}
	if session != nil {
		selected = *session
	}
	selected.Workspace, selected.WorkspaceCredential = owner, secret
	return &selected, nil
}

// Bound new records between maintenance sweeps. Never evict a pending request
// or break an existing resume credential just to admit a new record.
const (
	mcpWorkspaceLimit = 4096
	mcpRequestLimit   = 16384
)

func checkMCPRecordCapacity(dir string, limit int) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		names, err := f.Readdirnames(128)
		for _, name := range names {
			if strings.HasSuffix(name, ".json") {
				limit--
				if limit <= 0 {
					return errors.New("MCP record limit reached")
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
