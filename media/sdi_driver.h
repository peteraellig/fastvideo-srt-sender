// A PC without the Blackmagic Desktop Video driver has no DeckLink COM class. That is "no SDI cards here",
// not a failure: the device list is empty. Every other error stays an error.
#pragma once

// 0x80040154 = REGDB_E_CLASSNOTREG (class not registered), 0x80040111 = CO_E_CLASSSTRING-like loader errors are not included.
inline bool sdiDriverMissing(long hresult){return static_cast<unsigned long>(hresult)==0x80040154ul;}
