// Owned-window close interception. Deferred destruction is dispatched through
// the main window: deleting an engine inside its own close callback is unsafe.
extern "C" void _webviewChildCloseGoCallback(webview_t);
extern "C" void CgoWebViewSetChildClose(webview_t owner, int enabled) {
  if (!owner) return;
  auto *engine = static_cast<webview::webview *>(owner);
  if (enabled) engine->set_close_handler([owner] {
    _webviewChildCloseGoCallback(owner);
    return true;
  });
  else engine->set_close_handler({});
}

extern "C" int CgoWebViewPointerOutside(webview_t owner) {
#ifdef WEBVIEW_EDGE
  HWND hwnd = static_cast<HWND>(webview_get_window(owner));
  POINT point{}; RECT rect{};
  if (!hwnd || !IsWindowVisible(hwnd) || IsIconic(hwnd) ||
      !GetCursorPos(&point) || !GetWindowRect(hwnd, &rect) ||
      (GetAsyncKeyState(GetSystemMetrics(SM_SWAPBUTTON) ? VK_RBUTTON : VK_LBUTTON) & 0x8000)) return 0;
  return !PtInRect(&rect, point);
#else
  (void)owner; return 0;
#endif
}
