#include "webview.h"

#ifdef WEBVIEW_EDGE
#include <atomic>
#include <cstdint>
#include <limits>
#include <new>

extern "C" void _webviewProcessFailedGoCallback(webview_t, int, int, int,
                                                  int);
extern "C" void _webviewProcessFailedInstallGoCallback(int);

namespace {

enum process_failed_recovery {
  recovery_none = 0,
  recovery_reload_scheduled = 1,
  recovery_reload_already_pending = 2,
  recovery_reload_rate_limited = 3,
  recovery_reload_failed = 4,
  recovery_browser_recreate_required = 5,
};

constexpr int unavailable_exit_code = (std::numeric_limits<int>::min)();
constexpr IID iid_iunknown{0x00000000,
                           0x0000,
                           0x0000,
                           {0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}};

HRESULT get_core_webview(webview_t owner, ICoreWebView2 **value) {
  if (!owner || !value) {
    return E_POINTER;
  }
  *value = nullptr;
  auto *controller = static_cast<ICoreWebView2Controller *>(
      webview_get_native_handle(
          owner, WEBVIEW_NATIVE_HANDLE_KIND_BROWSER_CONTROLLER));
  if (!controller) {
    return E_NOINTERFACE;
  }
  return controller->get_CoreWebView2(value);
}

class process_failed_handler final
    : public ICoreWebView2ProcessFailedEventHandler {
public:
  explicit process_failed_handler(webview_t owner) : m_owner(owner) {}

  HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid, void **object) override {
    if (!object) {
      return E_POINTER;
    }
    *object = nullptr;
    if (!IsEqualIID(iid, iid_iunknown) &&
        !IsEqualIID(iid, IID_ICoreWebView2ProcessFailedEventHandler)) {
      return E_NOINTERFACE;
    }
    *object = static_cast<ICoreWebView2ProcessFailedEventHandler *>(this);
    AddRef();
    return S_OK;
  }

  ULONG STDMETHODCALLTYPE AddRef() override { return ++m_refs; }

  ULONG STDMETHODCALLTYPE Release() override {
    const auto refs = --m_refs;
    if (refs == 0) {
      delete this;
    }
    return refs;
  }

  HRESULT STDMETHODCALLTYPE
  Invoke(ICoreWebView2 * /*sender*/,
         ICoreWebView2ProcessFailedEventArgs *args) override {
    COREWEBVIEW2_PROCESS_FAILED_KIND kind =
        COREWEBVIEW2_PROCESS_FAILED_KIND_UNKNOWN_PROCESS_EXITED;
    if (!args || FAILED(args->get_ProcessFailedKind(&kind))) {
      notify(-1, -1, unavailable_exit_code, recovery_none);
      return S_OK;
    }

    int reason = -1;
    int exit_code = unavailable_exit_code;
    ICoreWebView2ProcessFailedEventArgs2 *details = nullptr;
    if (SUCCEEDED(args->QueryInterface(
            IID_ICoreWebView2ProcessFailedEventArgs2,
            reinterpret_cast<void **>(&details))) &&
        details) {
      COREWEBVIEW2_PROCESS_FAILED_REASON process_reason;
      if (SUCCEEDED(details->get_Reason(&process_reason))) {
        reason = static_cast<int>(process_reason);
      }
      details->get_ExitCode(&exit_code);
      details->Release();
    }

    const auto kind_value = static_cast<int>(kind);
    int recovery = recovery_none;
    if (kind == COREWEBVIEW2_PROCESS_FAILED_KIND_BROWSER_PROCESS_EXITED) {
      // Reload cannot recover a Closed WebView. Recreating it safely requires
      // replaying every document script/native binding, which this wrapper does
      // not retain; report the unrecovered state to the host instead.
      recovery = recovery_browser_recreate_required;
    } else if (kind ==
               COREWEBVIEW2_PROCESS_FAILED_KIND_RENDER_PROCESS_EXITED) {
      recovery = schedule_renderer_reload(kind_value, reason, exit_code);
    }
    notify(kind_value, reason, exit_code, recovery);
    return S_OK;
  }

private:
  struct reload_context {
    process_failed_handler *handler;
    int kind;
    int reason;
    int exit_code;
  };

  int schedule_renderer_reload(int kind, int reason, int exit_code) {
    if (m_reload_pending) {
      return recovery_reload_already_pending;
    }
    const auto now = GetTickCount64();
    if (m_reload_window_started == 0 || now - m_reload_window_started > 30000) {
      m_reload_window_started = now;
      m_reload_attempts = 0;
    }
    if (m_reload_attempts >= 2) {
      return recovery_reload_rate_limited;
    }
    auto *context = new (std::nothrow)
        reload_context{this, kind, reason, exit_code};
    if (!context) {
      return recovery_reload_failed;
    }
    m_reload_pending = true;
    ++m_reload_attempts;
    AddRef();
    try {
      webview_dispatch(m_owner, &reload_renderer, context);
    } catch (...) {
      m_reload_pending = false;
      --m_reload_attempts;
      Release();
      delete context;
      return recovery_reload_failed;
    }
    return recovery_reload_scheduled;
  }

  static void reload_renderer(webview_t owner, void *opaque) {
    auto *context = static_cast<reload_context *>(opaque);
    auto *handler = context->handler;
    handler->m_reload_pending = false;
    ICoreWebView2 *webview = nullptr;
    auto result = get_core_webview(owner, &webview);
    if (SUCCEEDED(result)) {
      result = webview->Reload();
      webview->Release();
    }
    if (FAILED(result)) {
      handler->notify(context->kind, context->reason, context->exit_code,
                      recovery_reload_failed);
    }
    delete context;
    handler->Release();
  }

  void notify(int kind, int reason, int exit_code, int recovery) const {
    _webviewProcessFailedGoCallback(m_owner, kind, reason, exit_code,
                                    recovery);
  }

  webview_t m_owner;
  std::atomic<ULONG> m_refs{1};
  ULONGLONG m_reload_window_started = 0;
  unsigned int m_reload_attempts = 0;
  bool m_reload_pending = false;
};

HRESULT install_process_failed_handler(webview_t owner) {
  ICoreWebView2 *webview = nullptr;
  auto result = get_core_webview(owner, &webview);
  if (FAILED(result)) {
    return result;
  }
  auto *handler = new (std::nothrow) process_failed_handler(owner);
  if (!handler) {
    webview->Release();
    return E_OUTOFMEMORY;
  }
  EventRegistrationToken token{};
  result = webview->add_ProcessFailed(handler, &token);
  handler->Release();
  webview->Release();
  return result;
}

} // namespace
#endif

extern "C" int CgoWebViewAvailable() {
#ifdef WEBVIEW_EDGE
  webview::detail::mswebview2::loader loader;
  LPWSTR version_info = nullptr;
  auto res = loader.get_available_browser_version_string(nullptr, &version_info);
  const bool ok = SUCCEEDED(res) && version_info && version_info[0] != L'\0';
  if (version_info) {
    CoTaskMemFree(version_info);
  }
  return ok ? 1 : 0;
#elif defined(WEBVIEW_GTK)
  const char *display = std::getenv("DISPLAY");
  const char *wayland = std::getenv("WAYLAND_DISPLAY");
  if ((!display || !display[0]) && (!wayland || !wayland[0])) {
    return 0;
  }
  return gtk_init_check(nullptr, nullptr) != FALSE ? 1 : 0;
#elif defined(WEBVIEW_COCOA)
  if (!objc_lookUpClass("WKWebView")) {
    return 0;
  }
  using session_copy_fn = void *(*)(void);
  using cf_release_fn = void (*)(void *);
  auto copy_session = reinterpret_cast<session_copy_fn>(
      dlsym(RTLD_DEFAULT, "CGSessionCopyCurrentDictionary"));
  auto cf_release =
      reinterpret_cast<cf_release_fn>(dlsym(RTLD_DEFAULT, "CFRelease"));
  if (copy_session && cf_release) {
    void *session = copy_session();
    if (!session) {
      return 0;
    }
    cf_release(session);
  }
  return 1;
#else
  return 0;
#endif
}

extern "C" webview_t CgoWebViewCreateWithUserDataFolder(
    int debug, void *window, const char *user_data_folder, int hidden) {
#ifdef WEBVIEW_EDGE
  (void)hidden; // The engine spawner supplies STARTUPINFO/SW_HIDE on Windows.
  auto *instance = new webview::webview(
      debug, window, user_data_folder ? user_data_folder : "");
  // The Win32 constructor creates its HWND before WebView2 initialization.
  // Require the entire embed sequence (controller, settings and visibility)
  // to finish, otherwise the first operation could target a partial WebView.
  if (!instance->window() || !instance->ready()) {
    delete instance;
    return nullptr;
  }
#ifdef WEBVIEW_EDGE
  const auto process_failed_result = install_process_failed_handler(instance);
  if (FAILED(process_failed_result)) {
    _webviewProcessFailedInstallGoCallback(
        static_cast<int32_t>(process_failed_result));
  }
#endif
  return instance;
#else
  (void)user_data_folder;
  auto *instance = new webview::webview(debug, window, hidden != 0);
  if (!instance->window() || !instance->widget()) {
    delete instance;
    return nullptr;
  }
  return instance;
#endif
}

#include "desktop_menu.h"
#include "tray.h"

#include "module_windows.h"
