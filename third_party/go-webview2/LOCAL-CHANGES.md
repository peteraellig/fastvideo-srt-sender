# Local changes

Copy of github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808 (MIT, see LICENSE), without `cmd` and `.github`.

- `Embed` returns false when the browser does not start. The original ended the whole program (`log.Fatalf`), and with it all streams.
- `WindowOptions.Hidden`: the window is created invisible, the caller places and shows it and then calls `ShowBrowser`. Without that call the window stays white: a browser made in an invisible window is invisible itself.
- Closing the window closes its browser (`Chromium.Close`), so the browser processes end.
- `Close` also gives back the browser objects, and a closed window is forgotten (about 5 handles stayed behind per opening).
- Settings of the browser that cannot be made are logged; the original ended the whole program (`log.Fatal`).
- Errors of the browser start are recognised (`int32`, the original tested an HRESULT as `int64`, which is never negative, and then crashed on a nil pointer).
