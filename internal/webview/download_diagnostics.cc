#define WEBVIEW_HEADER
#include "webview.h"
#include <cstdint>
#ifdef WEBVIEW_EDGE
#include "download_diagnostics_windows.h"
#include <map>
// Accessed only on the owning UI thread, including disable and Destroy.
static std::map<webview_t, multidex_native::download_capture *> download_captures;
#endif

extern "C" int32_t CgoWebViewSetDownloadCapture(webview_t owner, uint64_t generation) {
#ifdef WEBVIEW_EDGE
  auto old = download_captures.find(owner);
  if (old != download_captures.end()) {
    auto *value = old->second; download_captures.erase(old);
    value->close(); value->Release();
  }
  if (!generation) return S_OK;
  auto *controller = static_cast<ICoreWebView2Controller *>(webview_get_native_handle(owner, WEBVIEW_NATIVE_HANDLE_KIND_BROWSER_CONTROLLER));
  ICoreWebView2 *browser = nullptr;
  if (!controller) return E_NOINTERFACE;
  auto result = controller->get_CoreWebView2(&browser);
  if (FAILED(result) || !browser) return FAILED(result) ? result : E_NOINTERFACE;
  auto *capture = new multidex_native::download_capture(reinterpret_cast<uintptr_t>(owner), generation);
  result = capture->install(browser); browser->Release();
  if (SUCCEEDED(result)) download_captures.emplace(owner, capture);
  else capture->Release();
  return result;
#else
  (void)owner; (void)generation;
  return static_cast<int32_t>(0x80004001); // E_NOTIMPL, no effect on other platforms
#endif
}
