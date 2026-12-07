// Optional WebView2 Args3 ABI from Microsoft.Web.WebView2 SDK 1.0.1661.34.
// The SDK license retained in libs/mswebview2/LICENSE applies to these interface
// declarations. Keep the older SDK baseline; query support before using it.
#ifndef MULTIDEX_PERMISSION_ARGS_H
#define MULTIDEX_PERMISSION_ARGS_H
namespace multidex_native {
constexpr IID permission_args3_iid{0xe61670bc, 0x3dce, 0x4177,
                                  {0x86, 0xd2, 0xc6, 0x29, 0xae, 0x3c, 0xb6, 0xac}};
// Args2 appends Handled; Args3 then appends SavesInProfile. Retain that order.
struct permission_args3 : ICoreWebView2PermissionRequestedEventArgs {
  virtual HRESULT STDMETHODCALLTYPE get_Handled(BOOL *) = 0;
  virtual HRESULT STDMETHODCALLTYPE put_Handled(BOOL) = 0;
  virtual HRESULT STDMETHODCALLTYPE get_SavesInProfile(BOOL *) = 0;
  virtual HRESULT STDMETHODCALLTYPE put_SavesInProfile(BOOL) = 0;
};
} // namespace multidex_native
#endif
