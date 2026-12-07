// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Included once by webview.cc, before tray.h. This is an explicit desktop opt-in.
#pragma once

#ifdef WEBVIEW_COCOA
namespace multidex_desktop_menu {
using namespace webview::detail;
constexpr NSUInteger command_mask = 1u << 20; // NSEventModifierFlagCommand
constexpr NSUInteger shift_mask = 1u << 17;   // NSEventModifierFlagShift
constexpr size_t label_count = 15;
enum label_index { application, quit, edit, undo, redo, cut, copy, paste, select_all,
                   settings, hide, file, window, close, minimize };
struct menu_state {
  webview_t owner{}; // identity only, never an action target or dereferenced here
  id menu{};
  id items[label_count]{};
  id parents[label_count]{};
  id settings_target{};
  std::function<void()> on_settings;
  bool augmented{};
};
inline menu_state &state() { static menu_state value; return value; }
inline id app() { return objc::msg_send<id>("NSApplication"_cls, "sharedApplication"_sel); }
inline bool main_thread() { return objc::msg_send<BOOL>("NSThread"_cls, "isMainThread"_sel); }
inline id string(const char *value) { return objc::msg_send<id>("NSString"_cls, "stringWithUTF8String:"_sel, value); }
inline id new_menu(const char *title) {
  auto menu = objc::msg_send<id>(objc::msg_send<id>("NSMenu"_cls, "alloc"_sel), "initWithTitle:"_sel, string(title));
  objc::msg_send<void>(menu, "setAutoenablesItems:"_sel, YES);
  return menu;
}
inline id action_item(id menu, const char *title, SEL action, const char *key, NSUInteger modifiers) {
  auto item = objc::msg_send<id>(menu, "addItemWithTitle:action:keyEquivalent:"_sel, string(title), action, string(key));
  objc::msg_send<void>(item, "setTarget:"_sel, nullptr);
  objc::msg_send<void>(item, "setKeyEquivalentModifierMask:"_sel, modifiers);
  return item;
}
// Preserve existing shortcuts individually, including disabled foreign ones.
// One existing Edit command must not suppress unrelated Quit/window commands.
inline bool shortcut_exists(id menu, const char *wanted, NSUInteger modifiers, size_t depth, size_t &budget) {
  if (depth > 32) return true;
  constexpr NSUInteger shortcut_mask = (1u << 17) | (1u << 18) | (1u << 19) | (1u << 20);
  auto count = objc::msg_send<NSInteger>(menu, "numberOfItems"_sel);
  for (NSInteger i = 0; i < count; ++i) {
    if (!budget) return true;
    --budget;
    auto item = objc::msg_send<id>(menu, "itemAtIndex:"_sel, i);
    auto key = objc::msg_send<id>(objc::msg_send<id>(item, "keyEquivalent"_sel), "lowercaseString"_sel);
    auto mask = objc::msg_send<NSUInteger>(item, "keyEquivalentModifierMask"_sel) & shortcut_mask;
    if (mask == modifiers && objc::msg_send<BOOL>(key, "isEqualToString:"_sel, string(wanted))) return true;
    auto submenu = objc::msg_send<id>(item, "submenu"_sel);
    if (submenu && shortcut_exists(submenu, wanted, modifiers, depth + 1, budget)) return true;
  }
  return false;
}
inline bool attached(const menu_state &s) {
  if (!s.menu || objc::msg_send<id>(app(), "mainMenu"_sel) != s.menu) return false;
  for (size_t i=0; i<label_count; ++i) if (s.items[i]) {
    auto parent = objc::msg_send<id>(s.items[i], "menu"_sel);
    if (parent != s.parents[i]) return false;
    size_t depth = 0;
    while (parent && parent != s.menu && depth++ < 32) parent = objc::msg_send<id>(parent, "supermenu"_sel);
    if (parent != s.menu) return false;
  }
  return true;
}
inline void retain_items(menu_state &s) {
  // Retain our items independently, so a foreign removal/replacement cannot
  // leave label updates or teardown with dangling borrowed pointers.
  for (size_t i=0; i<label_count; ++i) if (s.items[i]) {
    objc::msg_send<id>(s.items[i], "retain"_sel);
    s.parents[i] = objc::msg_send<id>(objc::msg_send<id>(s.items[i], "menu"_sel), "retain"_sel);
  }
}
inline void update_labels(const char *const *labels) {
  auto &s = state();
  for (size_t i = 0; i < label_count; ++i) objc::msg_send<void>(s.items[i], "setTitle:"_sel, string(labels[i]));
  for (auto i : {application, edit, file, window}) {
    objc::msg_send<void>(objc::msg_send<id>(s.items[i], "submenu"_sel), "setTitle:"_sel, string(labels[i]));
  }
}
// The caller proves owned visible-host eligibility and an installed graceful
// Quit callback. Keeping construction separate allows a prohibited, windowless
// native fixture to test the actual menu implementation without activating UI.
inline int configure(webview_t owner, const char *const *labels, bool desktop_ready, std::function<void()> on_settings = {}) {
  if (!main_thread() || !owner || !labels) return -1;
  if (!desktop_ready) return 0;
  objc::autoreleasepool pool;
  auto &s = state();
  auto current = objc::msg_send<id>(app(), "mainMenu"_sel);
  if (s.owner == owner && attached(s)) { update_labels(labels); return s.augmented ? 3 : 1; }
  if (s.owner) return 2;
  auto menu = current ? objc::msg_send<id>(current, "retain"_sel) : new_menu(labels[application]);
  s.on_settings = std::move(on_settings);
  auto group = [&](label_index index) -> id {
    if (index == application && current && objc::msg_send<NSInteger>(menu, "numberOfItems"_sel)>0) {
      auto first = objc::msg_send<id>(objc::msg_send<id>(menu, "itemAtIndex:"_sel, NSInteger(0)), "submenu"_sel);
      if (first) return first;
    }
    if (!s.items[index]) {
      auto submenu = new_menu(labels[index]);
      s.items[index] = action_item(menu, labels[index], nullptr, "", 0);
      objc::msg_send<void>(s.items[index], "setSubmenu:"_sel, submenu);
      objc::msg_send<void>(submenu, "release"_sel);
    }
    return objc::msg_send<id>(s.items[index], "submenu"_sel);
  };
  auto add = [&](label_index index, label_index parent, SEL action, const char *key, NSUInteger modifiers) {
    size_t budget = 4096;
    if (!shortcut_exists(menu, key, modifiers, 0, budget)) s.items[index] = action_item(group(parent), labels[index], action, key, modifiers);
  };
  add(settings, application, "multidexOpenSettings:"_sel, ",", command_mask);
  add(hide, application, "hide:"_sel, "h", command_mask);
  add(quit, application, "terminate:"_sel, "q", command_mask);
  add(close, file, "performClose:"_sel, "w", command_mask);
  add(undo, edit, "undo:"_sel, "z", command_mask);
  add(redo, edit, "redo:"_sel, "z", command_mask | shift_mask);
  add(cut, edit, "cut:"_sel, "x", command_mask);
  add(copy, edit, "copy:"_sel, "c", command_mask);
  add(paste, edit, "paste:"_sel, "v", command_mask);
  add(select_all, edit, "selectAll:"_sel, "a", command_mask);
  add(minimize, window, "performMiniaturize:"_sel, "m", command_mask);
  if (s.items[settings]) {
    auto cls = objc_lookUpClass("MultidexDesktopMenuTarget");
    if (!cls) {
      cls = objc_allocateClassPair((Class)"NSObject"_cls, "MultidexDesktopMenuTarget", 0);
      class_addMethod(cls, "multidexOpenSettings:"_sel, (IMP)(+[](id, SEL, id) {
        auto &live = state();
        if (attached(live) && live.on_settings) { auto callback = live.on_settings; callback(); }
      }), "v@:@");
      class_addMethod(cls, "validateMenuItem:"_sel, (IMP)(+[](id, SEL, id) -> BOOL {
        return attached(state()) && static_cast<bool>(state().on_settings);
      }), "c@:@");
      objc_registerClassPair(cls);
    }
    s.settings_target = objc::msg_send<id>((id)cls, "new"_sel);
    objc::msg_send<void>(s.items[settings], "setTarget:"_sel, s.settings_target);
  }
  s.owner = owner;
  s.menu = menu; // retain the original +1 independently of NSApplication
  s.augmented = current != nullptr;
  retain_items(s);
  if (!current) objc::msg_send<void>(app(), "setMainMenu:"_sel, menu);
  return s.augmented ? 3 : 1;
}
inline bool labels(webview_t owner, const char *const *values) {
  if (!main_thread()) return false;
  auto &s = state();
  if (s.owner != owner || !attached(s)) return false;
  objc::autoreleasepool pool;
  update_labels(values);
  return true;
}
inline void remove(webview_t owner) {
  if (!main_thread()) return;
  auto &s = state();
  if (s.owner != owner || !s.menu) return;
  auto owned = s;
  s = menu_state{}; // clear ownership before AppKit can reenter
  // Remove only exact owned items from their retained parents. Existing or
  // replacement menus, their responders and their shortcuts remain untouched.
  for (size_t i=label_count; i-- > 0;) if (owned.items[i] && objc::msg_send<id>(owned.items[i], "menu"_sel) == owned.parents[i])
    objc::msg_send<void>(owned.parents[i], "removeItem:"_sel, owned.items[i]);
  if (!owned.augmented && objc::msg_send<id>(app(), "mainMenu"_sel) == owned.menu) {
    objc::msg_send<void>(app(), "setMainMenu:"_sel, nullptr);
  }
  for (auto item : owned.items) objc::msg_send<void>(item, "release"_sel);
  for (auto parent : owned.parents) objc::msg_send<void>(parent, "release"_sel);
  objc::msg_send<void>(owned.settings_target, "release"_sel);
  objc::msg_send<void>(owned.menu, "release"_sel);
}
} // namespace multidex_desktop_menu
#endif

extern "C" int CgoWebViewConfigureDesktopMenu(webview_t owner, const char *const *labels, size_t count) {
#ifdef WEBVIEW_COCOA
  if (!owner || !labels || count != multidex_desktop_menu::label_count || !multidex_desktop_menu::main_thread()) return -1;
  auto *engine = static_cast<webview::webview *>(owner);
  return multidex_desktop_menu::configure(owner, labels, engine->desktop_menu_host_ready(), [engine] {
    engine->eval("if (window.__APP__ && typeof window.__APP__.navigate === 'function') window.__APP__.navigate('settings');");
  });
#else
  (void)owner; (void)labels; (void)count;
  return 0;
#endif
}
extern "C" int CgoWebViewSetDesktopMenuLabels(webview_t owner, const char *const *labels, size_t count) {
#ifdef WEBVIEW_COCOA
  if (!owner || !labels || count != multidex_desktop_menu::label_count) return 0;
  return multidex_desktop_menu::labels(owner, labels) ? 1 : 0;
#else
  (void)owner; (void)labels; (void)count;
  return 0;
#endif
}
extern "C" void CgoWebViewRemoveDesktopMenu(webview_t owner) {
#ifdef WEBVIEW_COCOA
  multidex_desktop_menu::remove(owner);
#else
  (void)owner;
#endif
}
