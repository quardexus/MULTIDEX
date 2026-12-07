// Multidex diagnostic observer. Uses the bundled SDK, never changes downloads.
#pragma once
#include <atomic>
#include <algorithm>
#include <cstdint>
#include <string>
#include <vector>
#include <windows.h>
#include "WebView2.h"

extern "C" void _webviewDownloadEventGoCallback(uintptr_t, uint64_t, uint64_t,
    int, int, int64_t, const char *, const char *);

namespace multidex_native {
static constexpr IID download_iunknown{0x00000000,0x0000,0x0000,{0xC0,0x00,0x00,0x00,0x00,0x00,0x00,0x46}};
class download_capture final : public ICoreWebView2DownloadStartingEventHandler,
                               public ICoreWebView2StateChangedEventHandler {
  struct observation { ICoreWebView2DownloadOperation *operation; EventRegistrationToken token; uint64_t id; };
  std::atomic<ULONG> refs{1};
  uintptr_t owner;
  uint64_t generation, next = 0;
  ICoreWebView2_4 *browser = nullptr;
  EventRegistrationToken starting_token{};
  bool closed = false;
  std::vector<observation> active;

  struct invocation {
    download_capture *capture;
    explicit invocation(download_capture *value) : capture(value) { capture->AddRef(); }
    ~invocation() { capture->Release(); }
  };
  static std::string take_string(LPWSTR value) {
    std::string result;
    if (value) {
      const int size = WideCharToMultiByte(CP_UTF8, 0, value, -1, nullptr, 0, nullptr, nullptr);
      if (size > 0) {
        result.resize(size);
        WideCharToMultiByte(CP_UTF8, 0, value, -1, &result[0], size, nullptr, nullptr);
        result.resize(size - 1);
      }
    }
    CoTaskMemFree(value);
    return result;
  }
  void remove(ICoreWebView2DownloadOperation *operation) {
    auto it = std::find_if(active.begin(), active.end(), [=](const observation &v) { return v.operation == operation; });
    if (it == active.end()) return;
    const auto value = *it;
    active.erase(it); // erase before COM calls, which may re-enter
    value.operation->remove_StateChanged(value.token);
    value.operation->Release();
  }
public:
  download_capture(uintptr_t window, uint64_t epoch) : owner(window), generation(epoch) {}
  ~download_capture() { close(); }
  ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
  ULONG STDMETHODCALLTYPE Release() override { const auto left = --refs; if (!left) delete this; return left; }
  HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid, void **value) override {
    if (!value) return E_POINTER;
    *value = nullptr;
    if (IsEqualIID(iid, download_iunknown) || IsEqualIID(iid, IID_ICoreWebView2DownloadStartingEventHandler))
      *value = static_cast<ICoreWebView2DownloadStartingEventHandler *>(this);
    else if (IsEqualIID(iid, IID_ICoreWebView2StateChangedEventHandler))
      *value = static_cast<ICoreWebView2StateChangedEventHandler *>(this);
    else return E_NOINTERFACE;
    AddRef(); return S_OK;
  }
  HRESULT install(ICoreWebView2 *value) {
    auto result = value ? value->QueryInterface(IID_ICoreWebView2_4, reinterpret_cast<void **>(&browser)) : E_NOINTERFACE;
    if (FAILED(result) || !browser) { browser = nullptr; return FAILED(result) ? result : E_NOINTERFACE; }
    result = browser->add_DownloadStarting(this, &starting_token);
    if (FAILED(result)) { browser->Release(); browser = nullptr; }
    return result;
  }
  void close() {
    if (closed) return;
    closed = true;
    auto *old_browser = browser; browser = nullptr;
    auto previous = std::move(active); active.clear();
    if (old_browser) { old_browser->remove_DownloadStarting(starting_token); old_browser->Release(); }
    for (const auto &value : previous) {
      value.operation->remove_StateChanged(value.token);
      value.operation->Release();
    }
  }
  HRESULT STDMETHODCALLTYPE Invoke(ICoreWebView2 *, ICoreWebView2DownloadStartingEventArgs *args) override {
    invocation hold(this);
    if (closed || !args) return S_OK;
    if (active.size() >= 16) {
      _webviewDownloadEventGoCallback(owner, generation, 0, -2, 0, 0, "", "");
      return S_OK;
    }
    ICoreWebView2DownloadOperation *operation = nullptr;
    if (FAILED(args->get_DownloadOperation(&operation)) || !operation) return S_OK;
    EventRegistrationToken token{};
    if (FAILED(operation->add_StateChanged(this, &token))) { operation->Release(); return S_OK; }
    active.push_back({operation, token, ++next});
    // A small Blob may have completed before the subscription was established.
    Invoke(operation, static_cast<IUnknown *>(nullptr));
    return S_OK;
  }
  HRESULT STDMETHODCALLTYPE Invoke(ICoreWebView2DownloadOperation *operation, IUnknown *) override {
    invocation hold(this);
    if (closed || !operation) return S_OK;
    auto it = std::find_if(active.begin(), active.end(), [=](const observation &v) { return v.operation == operation; });
    if (it == active.end()) return S_OK;
    const auto id = it->id;
    COREWEBVIEW2_DOWNLOAD_STATE state;
    if (FAILED(operation->get_State(&state))) return S_OK;
    COREWEBVIEW2_DOWNLOAD_INTERRUPT_REASON reason = COREWEBVIEW2_DOWNLOAD_INTERRUPT_REASON_NONE;
    if (FAILED(operation->get_InterruptReason(&reason))) reason = static_cast<COREWEBVIEW2_DOWNLOAD_INTERRUPT_REASON>(-1);
    INT64 received = -1; operation->get_BytesReceived(&received);
    LPWSTR raw = nullptr;
    operation->get_Uri(&raw); const auto uri = take_string(raw);
    raw = nullptr;
    // Use the operation's FINAL path, never the earlier proposed starting path.
    if (state == COREWEBVIEW2_DOWNLOAD_STATE_COMPLETED) operation->get_ResultFilePath(&raw);
    const auto file = take_string(raw);
    if (state == COREWEBVIEW2_DOWNLOAD_STATE_COMPLETED) remove(operation);
    // INTERRUPTED may resume automatically: keep its bounded subscription.
    _webviewDownloadEventGoCallback(owner, generation, id, static_cast<int>(state),
        static_cast<int>(reason), received, uri.c_str(), file.c_str());
    return S_OK;
  }
};
} // namespace multidex_native
