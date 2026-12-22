// Test switch FVS_TEST_FAULT=<kind>:<seconds> (0.2.13): makes the media process fail in a way that cannot be produced on
// purpose otherwise, that many seconds after its start. Never set in normal use. The same in sender and receiver.
//   freeze    send: the main loop stands still (no status any more)
//   encoder   send: the thread of tile 1 stands still
//   gpulost   send: the graphics device counts as lost (driver reset)
//   decoder   receive: the decoder refuses every packet
//   download  receive: no picture comes back from the graphics card
//   stuck     receive: the decoder thread stands still
#pragma once
#include <windows.h>
#include <cstdlib>
#include <string>

namespace fault {
inline bool due(const char* kind){
    static const std::string set=[]{char v[32]{};const DWORD n=GetEnvironmentVariableA("FVS_TEST_FAULT",v,sizeof v);return std::string(v,n<sizeof v?n:0);}();
    if(set.empty())return false;
    static const ULONGLONG start=GetTickCount64();
    const auto colon=set.find(':');
    return colon!=std::string::npos&&set.compare(0,colon,kind)==0&&GetTickCount64()-start>=ULONGLONG(std::atoi(set.c_str()+colon+1))*1000;
}
}
