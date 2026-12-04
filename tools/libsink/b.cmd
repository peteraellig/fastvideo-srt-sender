@call "C:\Program Files\Microsoft Visual Studio\18\Community\VC\Auxiliary\Build\vcvars64.bat" >nul
cd /d %~dp0
cl /nologo /I"%LOCALAPPDATA%\FastVideoSenderBuild\srtwork\srt-install\include" libsink.c /link "%LOCALAPPDATA%\FastVideoSenderBuild\srtwork\srt-install\lib\srt.lib" ws2_32.lib
copy /y "%~dp0..\..\third_party\srt\bin\srt.dll" . >nul
