package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
)

const maxCachedSMS = 500

func (a *app) resolvedSMSStorePathLocked() (string, error) {
	if a.smsStorePath != "" {
		return a.smsStorePath, nil
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	a.smsStorePath = filepath.Join(configDir, "DJOneHub", "sms-cache.json")
	return a.smsStorePath, nil
}

// loadSMSCache loads previously persisted SMS messages from disk so backend
// restarts or sleep/wake cycles never wipe received SMS after ME auto-cleanup.
func (a *app) loadSMSCache() {
	if a.demo {
		return
	}
	a.smsMu.Lock()
	defer a.smsMu.Unlock()
	if a.smsCacheLoaded {
		return
	}
	a.smsCacheLoaded = true
	path, err := a.resolvedSMSStorePathLocked()
	if err != nil {
		log.Printf("SMS cache path unavailable: %v", err)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("load SMS cache %s failed: %v", path, err)
		}
		return
	}
	if len(data) == 0 {
		return
	}
	var cached []receivedSMS
	if err := json.Unmarshal(data, &cached); err != nil {
		log.Printf("parse SMS cache %s failed: %v", path, err)
		return
	}
	seen := make(map[string]bool, len(a.sms)+len(cached))
	for _, item := range a.sms {
		seen[smsCacheKey(item)] = true
	}
	for _, item := range cached {
		if item.Code == "" {
			item.Code = extractSMSCode(item.Content)
		}
		key := smsCacheKey(item)
		if seen[key] {
			continue
		}
		seen[key] = true
		a.sms = append(a.sms, item)
	}
	sort.SliceStable(a.sms, func(i, j int) bool {
		return a.sms[i].Timestamp.After(a.sms[j].Timestamp)
	})
	if len(a.sms) > maxCachedSMS {
		a.sms = a.sms[:maxCachedSMS]
	}
	if len(a.sms) > 0 {
		log.Printf("loaded %d cached SMS message(s) from %s", len(a.sms), path)
	}
}

func (a *app) persistSMSCacheLocked() error {
	if a.demo {
		return nil
	}
	path, err := a.resolvedSMSStorePathLocked()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	items := a.sms
	if items == nil {
		items = []receivedSMS{}
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}
