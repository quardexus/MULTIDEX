// SPDX-License-Identifier: BSD-3-Clause
#include <stdint.h>
#include <windows.h>

// Fractional client coordinates avoid trusting a JavaScript screen position or
// DPI claim. Only a real visible HWND in this process can receive the release.
extern "C" int mdx_native_drag_sample_at(uintptr_t window,int px,int py,int down_in,int escape_in,double *x,double *y,double *sx,double *sy,int *down,int *escape,int *hit) {
  POINT point{px,py};
  *sx=point.x;*sy=point.y;*x=0;*y=0;*hit=0;
  *down=down_in!=0;
  *escape=escape_in!=0;
  HWND root=reinterpret_cast<HWND>(window),under=WindowFromPoint(point);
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

extern "C" int mdx_native_drag_sample(void *window,double *x,double *y,double *sx,double *sy,int *down,int *escape,int *hit) {
  POINT point{};
  if(!GetCursorPos(&point))return 0;
  int primary = GetSystemMetrics(SM_SWAPBUTTON) ? VK_RBUTTON : VK_LBUTTON;
  int down_in=(GetAsyncKeyState(primary)&0x8000)!=0;
  int escape_in=(GetAsyncKeyState(VK_ESCAPE)&0x8000)!=0;
  return mdx_native_drag_sample_at(reinterpret_cast<uintptr_t>(window),point.x,point.y,down_in,escape_in,x,y,sx,sy,down,escape,hit);
}
