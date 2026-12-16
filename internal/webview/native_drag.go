// SPDX-License-Identifier: BSD-3-Clause
package webview

import (
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/quardexus/multidex/internal/nativedrag"
)

// NativeDragSampler observes pointer/button state relative to one owned window.
type NativeDragSampler func(view WebView, width, height float64) (nativedrag.Sample, bool)

// NativeDragCoordinator shares authority, not browser storage, across owned
// windows. Its lifecycle methods must run on the common WebView UI thread.
type NativeDragCoordinator struct {
	main    WebView
	engine  *nativedrag.Engine
	sampler NativeDragSampler
	windows map[nativedrag.Window]WebView
	ids     map[WebView]nativedrag.Window
	next    nativedrag.Window
	closed  bool
	stop    chan struct{}
	done    chan struct{}
	queued  atomic.Bool
}

func NewNativeDragCoordinator(main WebView) *NativeDragCoordinator {
	return NewNativeDragCoordinatorWithSampler(main, nil)
}

// NewNativeDragCoordinatorWithSampler uses sampler when non-nil (for offscreen
// tests that drive real HWNDs without SendInput) and falls back to the live OS
// cursor/keyboard sampler otherwise.
func NewNativeDragCoordinatorWithSampler(main WebView, sampler NativeDragSampler) *NativeDragCoordinator {
	if sampler == nil {
		sampler = nativeDragSample
	}
	c := &NativeDragCoordinator{main: main, engine: nativedrag.New(nil), sampler: sampler, windows: map[nativedrag.Window]WebView{}, ids: map[WebView]nativedrag.Window{}, stop: make(chan struct{}), done: make(chan struct{})}
	if nativeDragSupported && main != nil {
		go c.run()
	} else {
		close(c.done)
	}
	return c
}
func (c *NativeDragCoordinator) run() {
	defer close(c.done)
	timer := time.NewTicker(32 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-timer.C:
			if !c.engine.Active() || !c.queued.CompareAndSwap(false, true) {
				continue
			}
			c.main.Dispatch(func() {
				defer c.queued.Store(false)
				if !c.closed {
					c.emit(c.engine.Poll(c.sample()))
				}
			})
		}
	}
}
func (c *NativeDragCoordinator) sample() nativedrag.Sample {
	var result nativedrag.Sample
	for id, view := range c.windows {
		w, h := c.engine.Viewport(id)
		s, ok := c.sampler(view, w, h)
		if !ok {
			return nativedrag.Sample{Escape: true}
		}
		result = s
		if s.Window != 0 {
			s.Window = id
			return s
		}
	}
	return result
}
func (c *NativeDragCoordinator) emit(events []nativedrag.Event) {
	for _, event := range events {
		view := c.windows[event.Window]
		if view == nil {
			continue
		}
		raw, err := json.Marshal(event)
		if err != nil {
			continue
		}
		view.Eval("window.dispatchEvent(new CustomEvent('mdx:native-transfer',{detail:" + string(raw) + "}));")
	}
}
func (c *NativeDragCoordinator) Register(view WebView) error {
	if c == nil || c.closed || view == nil {
		return errors.New("native transfer coordinator is closed")
	}
	if _, ok := c.ids[view]; ok {
		return nil
	}
	c.next++
	id := c.next
	c.ids[view] = id
	c.windows[id] = view
	bindings := []struct {
		name     string
		callback any
	}{
		{"nativeTransferRegister", func(r nativedrag.Registration) (map[string]bool, error) {
			if !nativeDragSupported {
				return map[string]bool{"supported": false}, nil
			}
			events, err := c.engine.Register(id, r)
			c.emit(events)
			return map[string]bool{"supported": true}, err
		}},
		{"nativeTransferBegin", func(b nativedrag.Begin) (bool, error) {
			if !nativeDragSupported || c.closed {
				return false, nativedrag.ErrInvalid
			}
			events, err := c.engine.Start(id, b, c.sample())
			c.emit(events)
			return err == nil, err
		}},
		{"nativeTransferPrepared", func(p nativedrag.Prepared) error {
			if c.closed {
				return nativedrag.ErrInvalid
			}
			events, err := c.engine.Prepare(id, p)
			c.emit(events)
			return err
		}},
		{"nativeTransferCancel", func(offer string) {
			if !c.closed {
				c.emit(c.engine.Cancel(id, offer))
			}
		}},
	}
	for _, binding := range bindings {
		if err := view.Bind(binding.name, binding.callback); err != nil {
			c.Unregister(view)
			return err
		}
	}
	return nil
}
func (c *NativeDragCoordinator) Unregister(view WebView) {
	if c == nil {
		return
	}
	id, ok := c.ids[view]
	if !ok {
		return
	}
	delete(c.ids, view)
	delete(c.windows, id)
	c.emit(c.engine.Remove(id))
	for _, name := range []string{"nativeTransferRegister", "nativeTransferBegin", "nativeTransferPrepared", "nativeTransferCancel"} {
		_ = view.Unbind(name)
	}
}
func (c *NativeDragCoordinator) Close() {
	if c == nil || c.closed {
		return
	}
	c.closed = true
	close(c.stop)
	<-c.done
	for view := range c.ids {
		c.Unregister(view)
	}
}
