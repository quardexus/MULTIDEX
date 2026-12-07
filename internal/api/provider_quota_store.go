// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/quardexus/multidex/internal/securematerial"
)

const maxProviderQuotaStoreBytes int64 = 2 << 20

type persistedProviderQuota struct {
	Key         string    `json:"key"`
	MinuteStart time.Time `json:"minute_start"`
	HourStart   time.Time `json:"hour_start"`
	DayStart    time.Time `json:"day_start"`
	Requests    int       `json:"requests"`
	HourUnits   int64     `json:"hour_units"`
	DayUnits    int64     `json:"day_units"`
}

func validProviderQuotaCaller(value string) bool {
	caller := strings.TrimPrefix(value, "app:")
	alias, lineage, scoped := strings.Cut(caller, "@")
	if !moduleNameRe.MatchString(alias) {
		return false
	}
	return !scoped || strings.HasPrefix(lineage, "l1-") && len(lineage) <= 64 || lineage == "source-v1"
}

func loadProviderQuotaStore(path string) (map[string]*providerAppQuota, error) {
	out := make(map[string]*providerAppQuota)
	raw, err := securematerial.ReadBounded(path, maxProviderQuotaStoreBytes)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	var saved []persistedProviderQuota
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&saved); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("provider quota store must contain one JSON array")
	}
	if len(saved) > 4096 {
		return nil, fmt.Errorf("provider quota store has too many entries")
	}
	for _, entry := range saved {
		parts := strings.Split(entry.Key, "\x00")
		if len(parts) != 2 || !validProviderQuotaCaller(parts[0]) || strings.TrimSpace(parts[1]) == "" || len(parts[1]) > 256 ||
			entry.MinuteStart.IsZero() || entry.HourStart.IsZero() || entry.DayStart.IsZero() || entry.Requests < 0 ||
			entry.HourUnits < 0 || entry.DayUnits < 0 {
			return nil, fmt.Errorf("provider quota store contains an invalid entry")
		}
		if _, exists := out[entry.Key]; exists {
			return nil, fmt.Errorf("provider quota store contains duplicate entries")
		}
		out[entry.Key] = &providerAppQuota{
			minuteStart: entry.MinuteStart, hourStart: entry.HourStart, dayStart: entry.DayStart,
			requests: entry.Requests, hourUnits: entry.HourUnits, dayUnits: entry.DayUnits,
		}
	}
	return out, nil
}

func (s *Server) saveProviderQuotasLocked() error {
	if strings.TrimSpace(s.providerQuotaPath) == "" {
		return nil
	}
	saved := make([]persistedProviderQuota, 0, len(s.providerQuotas))
	for key, quota := range s.providerQuotas {
		if quota == nil {
			continue
		}
		saved = append(saved, persistedProviderQuota{
			Key: key, MinuteStart: quota.minuteStart, HourStart: quota.hourStart, DayStart: quota.dayStart,
			Requests: quota.requests, HourUnits: quota.hourUnits, DayUnits: quota.dayUnits,
		})
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].Key < saved[j].Key })
	raw, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return err
	}
	return securematerial.AtomicWrite(s.providerQuotaPath, raw, maxProviderQuotaStoreBytes)
}
