// SPDX-License-Identifier: BSD-3-Clause
#include <windows.h>

// Fractional client coordinates avoid trusting a JavaScript screen position or
// DPI claim. Only a real visible HWND in this process can receive the release.
extern "C" int mdx_native_drag_sample(void *window,double *x,double *y,double *sx,double *sy,int *down,int *escape,int *hit) {
  POINT point{};
  if(!GetCursorPos(&point))return 0;
  *sx=point.x;*sy=point.y;*x=0;*y=0;*hit=0;
  *down=(GetAsyncKeyState(VK_LBUTTON)&0x8000)!=0;
  *escape=(GetAsyncKeyState(VK_ESCAPE)&0x8000)!=0;
  HWND root=static_cast<HWND>(window),under=WindowFromPoint(point);
  DWORD process=0;
  if(!root||!IsWindow(root)||!IsWindowVisible(root)||IsIconic(root)||!under)return 1;
  HWND top=GetAncestor(under,GA_ROOT);GetWindowThreadProcessId(top,&process);
  if(top!=root||process!=GetCurrentProcessId())return 1;
  RECT rect{};
  if(!GetClientRect(root,&rect)||rect.right<=rect.left||rect.bottom<=rect.top||!ScreenToClient(root,&point))return 0;
  *x=static_cast<double>(point.x-rect.left)/(rect.right-rect.left);
  *y=static_cast<double>(point.y-rect.top)/(rect.bottom-rect.top);
  *hit=point.x>=rect.left&&point.y>=rect.top&&point.x<rect.right&&point.y<rect.bottom;
  return 1;
}
