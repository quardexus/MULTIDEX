// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus

package main

import (
	"encoding/json"
	"errors"
	"github.com/quardexus/multidex/internal/api"
	"github.com/quardexus/multidex/internal/modulewindow"
	"github.com/quardexus/multidex/internal/webview"
	"log"
	"net/url"
	"regexp"
	"time"
)

func startModuleWindows(main webview.WebView, server *api.Server, origin, profile string) func() {
	drag := webview.NewNativeDragCoordinator(main)
	if err := drag.Register(main); err != nil {
		log.Printf("Native module window transfer unavailable: %v", err)
		drag.Close()
		return func() {}
	}
	var manager *modulewindow.Manager
	manager = modulewindow.New(modulewindow.Hooks{
		Dispatch: main.Dispatch,
		Allowed:  server.NativeModuleWindowAllowed,
		Revoke:   server.CloseNativeModuleFrame,
		Notify: func(event modulewindow.Event) {
			data, _ := json.Marshal(event)
			main.Eval(`window.dispatchEvent(new CustomEvent('mdx:module-window',{detail:` + string(data) + `}))`)
		},
		Create: func(name, id string) (*modulewindow.Window, error) {
			location, err := url.Parse(origin)
			if err != nil || location.Scheme != "http" || location.Hostname() != "127.0.0.1" || location.User != nil {
				return nil, errors.New("module window requires canonical shell origin")
			}
			location.Path = "/module-window.html"
			location.RawQuery = ""
			location.Fragment = ""
			child := webview.NewWithOptions(webview.Options{UserDataFolder: profile})
			if child == nil {
				return nil, errors.New("native module window unavailable")
			}
			child.SetTitle(name)
			child.SetSize(1000, 720, webview.HintNone)
			setWindowIcon(child.Window())
			registered := false
			destroy := func() {
				if registered {
					server.CloseNativeModuleWindow(name, id)
					registered = false
				}
				drag.Unregister(child)
				child.Destroy()
			}
			fail := func(err error) (*modulewindow.Window, error) { destroy(); return nil, err }
			if !server.RegisterNativeModuleWindow(name, id) {
				return fail(errors.New("native module window owner unavailable"))
			}
			registered = true
			if err := drag.Register(child); err != nil {
				return fail(err)
			}
			if err := webview.SetCloseHandler(child, func() { manager.Close(id) }); err != nil {
				return fail(err)
			}
			bindings := map[string]interface{}{
				"nativeModuleWindowInfo":   func() map[string]string { return map[string]string{"name": name, "id": id} },
				"nativeModuleWindowTrack":  func(session string) bool { return manager.Track(id, session) },
				"nativeModuleWindowReady":  func() bool { return manager.Ready(id) },
				"nativeModuleWindowFailed": func() { manager.Fail(id) },
			}
			for key, callback := range moduleWindowDownloadBindings(name, func() bool { return registered },
				server.IsInstalledModuleOrigin,
				func(origin string, requestedAtMillis int64) string {
					return webview.ArmDownloadPermission(child, origin, requestedAtMillis)
				},
				func(leaseID string) { webview.RevokeDownloadPermission(child, leaseID) }) {
				bindings[key] = callback
			}
			for key, callback := range bindings {
				if err := child.Bind(key, callback); err != nil {
					return fail(err)
				}
			}
			return &modulewindow.Window{Destroy: destroy, Navigate: func() { child.Navigate(location.String()) }}, nil
		},
	})
	// Capture the physical release before the source session's asynchronous
	// revoke/verification barrier. Consuming an exact one-use reservation later
	// must not depend on where the user moved the mouse while waiting.
	type detachPermit struct {
		name string
		at   time.Time
	}
	permits := make(map[string]detachPermit)
	validID := regexp.MustCompile(`^[a-f0-9]{32}$`)
	_ = main.Bind("nativeModuleWindowReserve", func(name, id string) bool {
		now := time.Now()
		for key, permit := range permits {
			if now.Sub(permit.at) > time.Minute {
				delete(permits, key)
			}
		}
		if !validID.MatchString(id) || len(permits) >= 16 || !server.NativeModuleWindowAllowed(name) || !webview.PointerOutsideWindow(main) {
			return false
		}
		permits[id] = detachPermit{name, now}
		return true
	})
	_ = main.Bind("nativeModuleWindowList", manager.List)
	_ = main.Bind("nativeModuleWindowOpen", func(name, id string) bool {
		permit, ok := permits[id]
		delete(permits, id)
		return ok && permit.name == name && time.Since(permit.at) <= time.Minute && manager.Open(name, id)
	})
	_ = main.Bind("nativeModuleWindowCancel", func(id string) { delete(permits, id); manager.Close(id) })
	return func() { manager.CloseAll(); drag.Close() }
}
