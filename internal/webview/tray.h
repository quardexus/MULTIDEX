// SPDX-License-Identifier: BSD-3-Clause
// Copyright (c) 2026 Quardexus
// Included once by webview.cc, after the pinned platform implementation.
#pragma once
#include <algorithm>
#include <cstring>
#include <map>
#include <memory>
#include <string>
#include <vector>
#ifdef WEBVIEW_EDGE
#include <shellapi.h>
#elif defined(WEBVIEW_GTK)
#include <dlfcn.h>
#include <unistd.h>
#include <glib/gstdio.h>
#endif

extern "C" int _webviewTrayGoCallback(webview_t, int);

namespace multidex_tray {

class tray_base {
public:
  explicit tray_base(webview_t owner) : owner(owner) {}
  virtual ~tray_base() = default;
  virtual bool available() = 0;
  virtual void labels(const std::string &, const std::string &) = 0;
  virtual void restore() = 0;
  virtual void hide() = 0;
  virtual void minimize() = 0;
  virtual bool set_animation(int, int, const unsigned char *, const unsigned int *, int) { return false; }
  bool close_requested() {
    if (!_webviewTrayGoCallback(owner, 0)) return false;
    if (available()) hide();
    else minimize(); // Keep runtime alive and leave a taskbar/Dock affordance.
    return true;
  }
  void quit() {
    if (!_webviewTrayGoCallback(owner, 1)) webview_terminate(owner);
  }
  void lost_tray() { if (hidden && !available()) restore(); }
  webview_t owner;
  bool hidden = false;
};

#ifdef WEBVIEW_EDGE
static HICON create_hicon_from_bgra(int w, int h, const unsigned char *bgra) {
  if (w <= 0 || h <= 0 || w > 256 || h > 256 || !bgra) return nullptr;
  const size_t row_bytes = static_cast<size_t>(w) * 4u;
  const size_t xor_bytes = row_bytes * static_cast<size_t>(h);
  const size_t mask_stride = (static_cast<size_t>(w + 31) / 32u) * 4u;
  const size_t mask_bytes = mask_stride * static_cast<size_t>(h);
  std::vector<unsigned char> dib(sizeof(BITMAPINFOHEADER) + xor_bytes + mask_bytes, 0);

  BITMAPINFOHEADER header{};
  header.biSize = sizeof(BITMAPINFOHEADER);
  header.biWidth = w;
  header.biHeight = h * 2; // XOR color image + 1bpp AND mask, bottom-up rows.
  header.biPlanes = 1;
  header.biBitCount = 32;
  header.biCompression = BI_RGB;
  header.biSizeImage = static_cast<DWORD>(xor_bytes);
  std::memcpy(dib.data(), &header, sizeof(header));

  unsigned char *dst = dib.data() + sizeof(header);
  for (int y = 0; y < h; ++y) {
    const unsigned char *src_row = bgra + static_cast<size_t>(y) * row_bytes;
    unsigned char *dst_row = dst + static_cast<size_t>(h - 1 - y) * row_bytes;
    std::memcpy(dst_row, src_row, row_bytes);
  }
  return CreateIconFromResourceEx(
      dib.data(), static_cast<DWORD>(dib.size()), TRUE, 0x00030000, w, h, LR_DEFAULTCOLOR);
}

class native_tray final : public tray_base {
  static constexpr UINT tray_message = WM_APP + 0x271;
  static constexpr UINT anim_timer_id = 2;
  HWND sink = nullptr;
  NOTIFYICONDATAW icon{};
  HICON fallback_icon = nullptr;
  std::vector<HICON> anim_frames;
  std::vector<UINT> anim_delays;
  size_t anim_index = 0;
  bool added = false;
  UINT taskbar_created = RegisterWindowMessageW(L"TaskbarCreated");
  std::wstring show_label, quit_label;

  HWND window() const { return static_cast<HWND>(webview_get_window(owner)); }
  ICoreWebView2Controller *controller() const {
    return static_cast<ICoreWebView2Controller *>(webview_get_native_handle(owner, WEBVIEW_NATIVE_HANDLE_KIND_BROWSER_CONTROLLER));
  }
  void arm_animation_timer() {
    if (!sink) return;
    if (added && anim_frames.size() > 1 && anim_index < anim_delays.size()) {
      SetTimer(sink, anim_timer_id, anim_delays[anim_index], nullptr);
    } else {
      KillTimer(sink, anim_timer_id);
    }
  }
  bool update_icon_bitmap() {
    if (!added || !sink || !icon.hIcon) return false;
    NOTIFYICONDATAW patch{};
    patch.cbSize = sizeof(patch);
    patch.hWnd = sink;
    patch.uID = icon.uID;
    patch.uFlags = NIF_ICON;
    patch.hIcon = icon.hIcon;
    if (!Shell_NotifyIconW(NIM_MODIFY, &patch)) {
      added = false;
      return false;
    }
    return true;
  }
  void clear_animation() {
    if (sink) KillTimer(sink, anim_timer_id);
    icon.hIcon = fallback_icon;
    for (HICON frame : anim_frames) {
      if (frame) DestroyIcon(frame);
    }
    anim_frames.clear();
    anim_delays.clear();
    anim_index = 0;
  }
  void advance_animation() {
    if (!sink || !added || anim_frames.size() <= 1) {
      if (sink) KillTimer(sink, anim_timer_id);
      return;
    }
    anim_index = (anim_index + 1) % anim_frames.size();
    icon.hIcon = anim_frames[anim_index];
    if (!update_icon_bitmap()) {
      KillTimer(sink, anim_timer_id);
      lost_tray();
      return;
    }
    arm_animation_timer();
  }
  bool add_icon() {
    if (!sink || !icon.hIcon) return false;
    added = Shell_NotifyIconW(NIM_ADD, &icon) != FALSE;
    if (added) {
      icon.uVersion = NOTIFYICON_VERSION_4;
      Shell_NotifyIconW(NIM_SETVERSION, &icon);
      arm_animation_timer();
    }
    return added;
  }
  void menu() {
    auto popup = CreatePopupMenu();
    if (!popup) return;
    AppendMenuW(popup, MF_STRING, 1, show_label.c_str());
    AppendMenuW(popup, MF_SEPARATOR, 0, nullptr);
    AppendMenuW(popup, MF_STRING, 2, quit_label.c_str());
    SetMenuDefaultItem(popup, 1, FALSE);
    POINT position{};
    GetCursorPos(&position);
    SetForegroundWindow(sink);
    auto command = TrackPopupMenu(popup, TPM_RETURNCMD | TPM_NONOTIFY | TPM_RIGHTBUTTON,
                                 position.x, position.y, 0, sink, nullptr);
    PostMessageW(sink, WM_NULL, 0, 0);
    DestroyMenu(popup);
    if (command == 1) restore();
    else if (command == 2) quit();
  }
  static LRESULT CALLBACK messages(HWND hwnd, UINT message, WPARAM wp, LPARAM lp) {
    auto *self = reinterpret_cast<native_tray *>(GetWindowLongPtrW(hwnd, GWLP_USERDATA));
    if (message == WM_NCCREATE) {
      self = static_cast<native_tray *>(reinterpret_cast<CREATESTRUCTW *>(lp)->lpCreateParams);
      SetWindowLongPtrW(hwnd, GWLP_USERDATA, reinterpret_cast<LONG_PTR>(self));
    }
    if (self) {
      if (self->taskbar_created && message == self->taskbar_created) {
        if (self->added) {
          Shell_NotifyIconW(NIM_DELETE, &self->icon);
        }
        self->added = false;
        if (!self->add_icon()) {
          self->lost_tray();
        }
        return 0;
      }
      if (message == tray_message) {
        auto event = LOWORD(lp); // Works with both legacy and version-4 notifications.
        if (event == WM_LBUTTONUP || event == WM_LBUTTONDBLCLK || event == NIN_SELECT || event == NIN_KEYSELECT) self->restore();
        else if (event == WM_RBUTTONUP || event == WM_CONTEXTMENU) self->menu();
        return 0;
      }
      if (message == WM_TIMER && wp == 1) {
        self->lost_tray();
        return 0;
      }
      if (message == WM_TIMER && wp == anim_timer_id) {
        self->advance_animation();
        return 0;
      }
      if (message == WM_ENDSESSION && wp) {
        self->quit();
        return 0;
      }
    }
    return DefWindowProcW(hwnd, message, wp, lp);
  }

public:
  native_tray(webview_t owner, const char *tooltip, const unsigned char *, size_t) : tray_base(owner) {
    WNDCLASSEXW cls{};
    cls.cbSize = sizeof(cls);
    cls.hInstance = GetModuleHandleW(nullptr);
    cls.lpszClassName = L"MultidexTrayCallback";
    cls.lpfnWndProc = messages;
    if (!RegisterClassExW(&cls) && GetLastError() != ERROR_CLASS_ALREADY_EXISTS) return;
    // A hidden top-level window receives TaskbarCreated; HWND_MESSAGE does not.
    sink = CreateWindowExW(WS_EX_TOOLWINDOW | WS_EX_NOACTIVATE, cls.lpszClassName, L"",
                          WS_POPUP, 0, 0, 0, 0, nullptr, nullptr, cls.hInstance, this);
    if (!sink) return;
    icon.cbSize = sizeof(icon);
    icon.hWnd = sink;
    icon.uID = 1;
    icon.uFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP | NIF_SHOWTIP;
    icon.uCallbackMessage = tray_message;
    fallback_icon = reinterpret_cast<HICON>(SendMessageW(window(), WM_GETICON, ICON_SMALL, 0));
    if (!fallback_icon) fallback_icon = reinterpret_cast<HICON>(SendMessageW(window(), WM_GETICON, ICON_BIG, 0));
    if (!fallback_icon) fallback_icon = LoadIconW(nullptr, MAKEINTRESOURCEW(32512));
    icon.hIcon = fallback_icon;
    auto tip = webview::detail::widen_string(tooltip);
    wcsncpy(icon.szTip, tip.c_str(), sizeof(icon.szTip) / sizeof(wchar_t) - 1);
    add_icon();
    SetTimer(sink, 1, 2000, nullptr);
  }
  ~native_tray() override {
    if (added) Shell_NotifyIconW(NIM_DELETE, &icon);
    clear_animation();
    if (sink) { KillTimer(sink, 1); DestroyWindow(sink); }
  }
  bool set_animation(int w, int h, const unsigned char *bgra, const unsigned int *delays, int count) override {
    if (w <= 0 || h <= 0 || w > 256 || h > 256 || !bgra || !delays || count <= 0) return false;
    const size_t frame_bytes = static_cast<size_t>(w) * static_cast<size_t>(h) * 4u;
    std::vector<HICON> built;
    std::vector<UINT> built_delays;
    built.reserve(static_cast<size_t>(count));
    built_delays.reserve(static_cast<size_t>(count));
    for (int i = 0; i < count; ++i) {
      HICON handle = create_hicon_from_bgra(w, h, bgra + static_cast<size_t>(i) * frame_bytes);
      if (!handle) {
        for (HICON created : built) DestroyIcon(created);
        return false;
      }
      built.push_back(handle);
      built_delays.push_back((std::max)(static_cast<UINT>(delays[i]), static_cast<UINT>(16)));
    }
    clear_animation();
    anim_frames = std::move(built);
    anim_delays = std::move(built_delays);
    anim_index = 0;
    icon.hIcon = anim_frames[0];
    if (added) {
      update_icon_bitmap();
      arm_animation_timer();
    }
    return true;
  }
  bool available() override {
    if (added && !Shell_NotifyIconW(NIM_MODIFY, &icon)) added = false;
    return added;
  }
  void labels(const std::string &show, const std::string &quit_text) override {
    show_label = webview::detail::widen_string(show);
    quit_label = webview::detail::widen_string(quit_text);
  }
  void hide() override {
    auto hwnd = window();
    if (!hwnd) return;
    if (auto *view = controller()) view->put_IsVisible(FALSE);
    hidden = true;
    ShowWindow(hwnd, SW_HIDE);
  }
  void minimize() override {
    if (auto hwnd = window()) ShowWindow(hwnd, SW_MINIMIZE);
  }
  void restore() override {
    auto hwnd = window();
    if (!hwnd) return;
    hidden = false;
    ShowWindow(hwnd, IsIconic(hwnd) ? SW_RESTORE : SW_SHOW);
    // Retain the document and reuse the restore sizing path; never reload it.
    SendMessageW(hwnd, WM_SIZE, IsZoomed(hwnd) ? SIZE_MAXIMIZED : SIZE_RESTORED, 0);
    if (auto *view = controller()) {
      view->NotifyParentWindowPositionChanged();
      view->put_IsVisible(TRUE);
    }
    SetForegroundWindow(hwnd);
  }
};

#elif defined(WEBVIEW_COCOA)
using namespace webview::detail;
class native_tray final : public tray_base {
  id item = nullptr, menu = nullptr, target = nullptr, show_item = nullptr, quit_item = nullptr;
  static const void *association() { static char key; return &key; }
  static native_tray *associated(id object) {
    return reinterpret_cast<native_tray *>(objc_getAssociatedObject(object, association()));
  }
  static id string(const std::string &text) {
    return objc::msg_send<id>("NSString"_cls, "stringWithUTF8String:"_sel, text.c_str());
  }
  id window() const { return static_cast<id>(webview_get_window(owner)); }
public:
  native_tray(webview_t owner, const char *tooltip, const unsigned char *png, size_t size) : tray_base(owner) {
    objc::autoreleasepool pool;
    auto cls = objc_lookUpClass("MultidexTrayTarget");
    if (!cls) {
      cls = objc_allocateClassPair((Class)"NSObject"_cls, "MultidexTrayTarget", 0);
      class_addMethod(cls, "multidexShow:"_sel, (IMP)(+[](id self, SEL, id) { if (auto *tray = associated(self)) tray->restore(); }), "v@:@");
      class_addMethod(cls, "multidexQuit:"_sel, (IMP)(+[](id self, SEL, id) { if (auto *tray = associated(self)) tray->quit(); }), "v@:@");
      objc_registerClassPair(cls);
    }
    target = objc::msg_send<id>((id)cls, "new"_sel);
    objc_setAssociatedObject(target, association(), reinterpret_cast<id>(this), OBJC_ASSOCIATION_ASSIGN);
    auto bar = objc::msg_send<id>("NSStatusBar"_cls, "systemStatusBar"_sel);
    item = objc::msg_send<id>(bar, "statusItemWithLength:"_sel, CGFloat(24));
    if (!item) return;
    objc::msg_send<void>(item, "retain"_sel);
    // Do not permit a drag to remove the only status-menu affordance.
    objc::msg_send<void>(item, "setBehavior:"_sel, NSUInteger(0));
    auto button = objc::msg_send<id>(item, "button"_sel);
    objc::msg_send<void>(button, "setToolTip:"_sel, string(tooltip));
    auto data = objc::msg_send<id>("NSData"_cls, "dataWithBytes:length:"_sel, png, NSUInteger(size));
    auto image = objc::msg_send<id>(objc::msg_send<id>("NSImage"_cls, "alloc"_sel), "initWithData:"_sel, data);
    if (image) {
      objc::msg_send<void>(image, "setSize:"_sel, CGSizeMake(18, 18));
      objc::msg_send<void>(button, "setImage:"_sel, image);
      objc::msg_send<void>(image, "release"_sel);
    } else {
      objc::msg_send<void>(button, "setTitle:"_sel, "MDX"_str);
    }
    menu = objc::msg_send<id>(objc::msg_send<id>("NSMenu"_cls, "alloc"_sel), "initWithTitle:"_sel, string(tooltip));
    show_item = objc::msg_send<id>(menu, "addItemWithTitle:action:keyEquivalent:"_sel, "Open"_str, "multidexShow:"_sel, ""_str);
    objc::msg_send<void>(show_item, "setTarget:"_sel, target);
    objc::msg_send<void>(menu, "addItem:"_sel, objc::msg_send<id>("NSMenuItem"_cls, "separatorItem"_sel));
    quit_item = objc::msg_send<id>(menu, "addItemWithTitle:action:keyEquivalent:"_sel, "Quit"_str, "multidexQuit:"_sel, ""_str);
    objc::msg_send<void>(quit_item, "setTarget:"_sel, target);
    objc::msg_send<void>(item, "setMenu:"_sel, menu);
  }
  ~native_tray() override {
    objc::autoreleasepool pool;
    if (item) {
      auto bar = objc::msg_send<id>("NSStatusBar"_cls, "systemStatusBar"_sel);
      objc::msg_send<void>(bar, "removeStatusItem:"_sel, item);
      objc::msg_send<void>(item, "release"_sel);
    }
    if (menu) objc::msg_send<void>(menu, "release"_sel);
    if (target) {
      objc_setAssociatedObject(target, association(), nullptr, OBJC_ASSOCIATION_ASSIGN);
      objc::msg_send<void>(target, "release"_sel);
    }
  }
  bool available() override { return item && objc::msg_send<BOOL>(item, "isVisible"_sel); }
  void labels(const std::string &show, const std::string &quit_text) override {
    objc::autoreleasepool pool;
    objc::msg_send<void>(show_item, "setTitle:"_sel, string(show));
    objc::msg_send<void>(quit_item, "setTitle:"_sel, string(quit_text));
  }
  void hide() override { hidden = true; objc::msg_send<void>(window(), "orderOut:"_sel, nullptr); }
  void minimize() override { objc::msg_send<void>(window(), "miniaturize:"_sel, nullptr); }
  void restore() override {
    auto current = window();
    if (!current) return;
    hidden = false;
    objc::msg_send<void>(current, "deminiaturize:"_sel, nullptr);
    objc::msg_send<void>(current, "makeKeyAndOrderFront:"_sel, nullptr);
    auto app = objc::msg_send<id>("NSApplication"_cls, "sharedApplication"_sel);
    objc::msg_send<void>(app, "activateIgnoringOtherApps:"_sel, YES);
  }
};

#elif defined(WEBVIEW_GTK)
// AppIndicator is optional at runtime. No new build/link dependency is added.
// Once registered, its GTypes keep code pointers, so retain the library handle
// for the process lifetime even after an individual tray is destroyed.
struct indicator_api {
  using create_type = GObject *(*)(const char *, const char *, int);
  using status_type = void (*)(GObject *, int);
  using menu_type = void (*)(GObject *, GtkMenu *);
  create_type create = nullptr;
  status_type status = nullptr;
  menu_type menu = nullptr;
  indicator_api() {
    for (auto name : {"libayatana-appindicator3.so.1", "libappindicator3.so.1"}) {
      auto *module = dlopen(name, RTLD_LAZY | RTLD_LOCAL);
      if (!module) continue;
      auto make = reinterpret_cast<create_type>(dlsym(module, "app_indicator_new"));
      auto state = reinterpret_cast<status_type>(dlsym(module, "app_indicator_set_status"));
      auto attach = reinterpret_cast<menu_type>(dlsym(module, "app_indicator_set_menu"));
      if (make && state && attach) { create = make; status = state; menu = attach; return; }
      dlclose(module);
    }
  }
};

class native_tray final : public tray_base {
  GtkStatusIcon *icon = nullptr;
  GtkWidget *menu = nullptr, *show_item = nullptr, *quit_item = nullptr;
  GObject *indicator = nullptr;
  bool indicator_connected = false;
  gchar *icon_path = nullptr;
  static indicator_api &api() { static indicator_api value; return value; }
  GtkWidget *window() const { return static_cast<GtkWidget *>(webview_get_window(owner)); }
  void connection_changed(bool connected) {
    indicator_connected = connected;
    // Keep AppIndicator's own legacy fallback passive. The host checks its own
    // XEmbed icon and never assumes that merely creating one made it visible.
    api().status(indicator, connected ? 1 : 0);
    gtk_status_icon_set_visible(icon, connected ? FALSE : TRUE);
    lost_tray();
  }
  void write_icon(const unsigned char *png, size_t size) {
    GError *error = nullptr;
    auto fd = g_file_open_tmp("multidex-tray-XXXXXX", &icon_path, &error);
    if (error) g_error_free(error);
    if (fd < 0) return;
    size_t offset = 0;
    while (offset < size) {
      auto count = write(fd, png + offset, size - offset);
      if (count <= 0) break;
      offset += static_cast<size_t>(count);
    }
    close(fd);
    if (offset != size) { g_unlink(icon_path); g_free(icon_path); icon_path = nullptr; }
  }
public:
  native_tray(webview_t owner, const char *tooltip, const unsigned char *png, size_t size) : tray_base(owner) {
    menu = gtk_menu_new();
    g_object_ref_sink(menu);
    show_item = gtk_menu_item_new_with_label("Open");
    quit_item = gtk_menu_item_new_with_label("Quit");
    gtk_menu_shell_append(GTK_MENU_SHELL(menu), show_item);
    gtk_menu_shell_append(GTK_MENU_SHELL(menu), gtk_separator_menu_item_new());
    gtk_menu_shell_append(GTK_MENU_SHELL(menu), quit_item);
    g_signal_connect(show_item, "activate", G_CALLBACK(+[](GtkMenuItem *, gpointer data) { static_cast<native_tray *>(data)->restore(); }), this);
    g_signal_connect(quit_item, "activate", G_CALLBACK(+[](GtkMenuItem *, gpointer data) { static_cast<native_tray *>(data)->quit(); }), this);
    gtk_widget_show_all(menu);
    auto loader = gdk_pixbuf_loader_new();
    GError *error = nullptr;
    gdk_pixbuf_loader_write(loader, png, size, &error);
    if (error) { g_error_free(error); error = nullptr; }
    gdk_pixbuf_loader_close(loader, &error);
    if (error) g_error_free(error);
    auto pixbuf = gdk_pixbuf_loader_get_pixbuf(loader);
    icon = pixbuf ? gtk_status_icon_new_from_pixbuf(pixbuf) : gtk_status_icon_new_from_icon_name("application-x-executable");
    g_object_unref(loader);
    gtk_status_icon_set_title(icon, tooltip);
    gtk_status_icon_set_tooltip_text(icon, tooltip);
    g_signal_connect(icon, "activate", G_CALLBACK(+[](GtkStatusIcon *, gpointer data) { static_cast<native_tray *>(data)->restore(); }), this);
    g_signal_connect(icon, "popup-menu", G_CALLBACK(+[](GtkStatusIcon *icon, guint button, guint time, gpointer data) {
      auto *self = static_cast<native_tray *>(data);
      gtk_menu_popup(GTK_MENU(self->menu), nullptr, nullptr, gtk_status_icon_position_menu, icon, button, time);
    }), this);
    g_signal_connect(icon, "notify::embedded", G_CALLBACK(+[](GObject *, GParamSpec *, gpointer data) { static_cast<native_tray *>(data)->lost_tray(); }), this);
    gtk_status_icon_set_visible(icon, TRUE);
    if (api().create) {
      write_icon(png, size);
      auto name = std::string("multidex-") + std::to_string(reinterpret_cast<uintptr_t>(owner));
      indicator = api().create(name.c_str(), icon_path ? icon_path : "application-x-executable", 0);
      if (indicator) {
        g_signal_connect(indicator, "connection-changed", G_CALLBACK(+[](GObject *, gboolean connected, gpointer data) { static_cast<native_tray *>(data)->connection_changed(connected != FALSE); }), this);
        if (g_signal_lookup("activate", G_OBJECT_TYPE(indicator))) {
          g_signal_connect(indicator, "activate", G_CALLBACK(+[](GObject *, gint, gint, gpointer data) { static_cast<native_tray *>(data)->restore(); }), this);
        }
        api().menu(indicator, GTK_MENU(menu));
        api().status(indicator, 0);
      }
    }
  }
  ~native_tray() override {
    if (indicator) {
      g_signal_handlers_disconnect_by_data(indicator, this);
      api().status(indicator, 0);
      g_object_unref(indicator);
    }
    if (icon) {
      g_signal_handlers_disconnect_by_data(icon, this);
      gtk_status_icon_set_visible(icon, FALSE);
      g_object_unref(icon);
    }
    if (show_item) g_signal_handlers_disconnect_by_data(show_item, this);
    if (quit_item) g_signal_handlers_disconnect_by_data(quit_item, this);
    if (menu) { gtk_widget_destroy(menu); g_object_unref(menu); }
    if (icon_path) { g_unlink(icon_path); g_free(icon_path); }
  }
  bool available() override {
    return indicator_connected || (icon && gtk_status_icon_get_visible(icon) && gtk_status_icon_is_embedded(icon));
  }
  void labels(const std::string &show, const std::string &quit_text) override {
    gtk_menu_item_set_label(GTK_MENU_ITEM(show_item), show.c_str());
    gtk_menu_item_set_label(GTK_MENU_ITEM(quit_item), quit_text.c_str());
  }
  void hide() override { if (auto current = window()) { hidden = true; gtk_widget_hide(current); } }
  void minimize() override { if (auto current = window()) gtk_window_iconify(GTK_WINDOW(current)); }
  void restore() override {
    if (auto current = window()) {
      hidden = false;
      gtk_widget_show(current);
      gtk_window_deiconify(GTK_WINDOW(current));
      gtk_window_present(GTK_WINDOW(current));
    }
  }
};
#endif

static std::map<webview_t, std::unique_ptr<native_tray>> trays;

} // namespace multidex_tray

extern "C" int CgoWebViewConfigureTray(webview_t owner, const char *tooltip, const char *show, const char *quit,
                                         const unsigned char *png, size_t size) {
  if (!owner || !webview_get_window(owner)) return -1;
  auto &tray = multidex_tray::trays[owner];
  if (!tray) tray.reset(new multidex_tray::native_tray(owner, tooltip, png, size));
  tray->labels(show, quit);
  auto *engine = static_cast<webview::webview *>(owner);
  auto *value = tray.get();
  engine->set_close_handler([value] { return value->close_requested(); });
  engine->set_reopen_handler([value] { value->restore(); });
  engine->set_quit_handler([owner] { _webviewTrayGoCallback(owner, 2); });
  return tray->available() ? 1 : 0;
}

extern "C" void CgoWebViewRemoveTray(webview_t owner) {
  // Remove our Quit item before clearing the graceful application handler.
  CgoWebViewRemoveDesktopMenu(owner);
  auto found = multidex_tray::trays.find(owner);
  if (found == multidex_tray::trays.end()) return;
  auto *engine = static_cast<webview::webview *>(owner);
  engine->set_close_handler({});
  engine->set_reopen_handler({});
  engine->set_quit_handler({});
  multidex_tray::trays.erase(found);
}

extern "C" void CgoWebViewSetTrayLabels(webview_t owner, const char *show, const char *quit) {
  auto found = multidex_tray::trays.find(owner);
  if (found != multidex_tray::trays.end()) found->second->labels(show, quit);
}

extern "C" int CgoWebViewTrayIconSize() {
#ifdef WEBVIEW_EDGE
  int size = GetSystemMetrics(SM_CXSMICON);
  return size > 0 ? size : 16;
#else
  return 32;
#endif
}

extern "C" int CgoWebViewSetTrayFrames(webview_t owner, int width, int height,
                                       const unsigned char *bgra,
                                       const unsigned int *delays_ms, int count) {
  auto found = multidex_tray::trays.find(owner);
  if (found == multidex_tray::trays.end()) return 0;
  return found->second->set_animation(width, height, bgra, delays_ms, count) ? 1 : 0;
}

extern "C" int CgoWebViewValidateTrayIconBGRA(int width, int height, const unsigned char *bgra) {
#ifdef WEBVIEW_EDGE
  HICON handle = multidex_tray::create_hicon_from_bgra(width, height, bgra);
  if (!handle) return 0;
  return DestroyIcon(handle) ? 1 : 0;
#else
  (void)width;
  (void)height;
  (void)bgra;
  return 1;
#endif
}

extern "C" void CgoWebViewAcknowledgeApplicationTermination() {
#ifdef WEBVIEW_COCOA
  webview::detail::cocoa_acknowledge_termination();
#endif
}

extern "C" void CgoWebViewRestoreWindow(webview_t owner) {
  auto found = multidex_tray::trays.find(owner);
  if (found != multidex_tray::trays.end()) { found->second->restore(); return; }
  auto window = webview_get_window(owner);
  if (!window) return;
#ifdef WEBVIEW_EDGE
  auto hwnd = static_cast<HWND>(window);
  ShowWindow(hwnd, IsIconic(hwnd) ? SW_RESTORE : SW_SHOW);
  SetForegroundWindow(hwnd);
#elif defined(WEBVIEW_COCOA)
  using namespace webview::detail;
  objc::msg_send<void>(static_cast<id>(window), "deminiaturize:"_sel, nullptr);
  objc::msg_send<void>(static_cast<id>(window), "makeKeyAndOrderFront:"_sel, nullptr);
  objc::msg_send<void>(objc::msg_send<id>("NSApplication"_cls, "sharedApplication"_sel), "activateIgnoringOtherApps:"_sel, YES);
#elif defined(WEBVIEW_GTK)
  gtk_widget_show(GTK_WIDGET(window));
  gtk_window_deiconify(GTK_WINDOW(window));
  gtk_window_present(GTK_WINDOW(window));
#endif
}
