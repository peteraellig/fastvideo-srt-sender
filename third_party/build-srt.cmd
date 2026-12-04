@echo off
rem Builds third_party\srt\bin\srt.dll (libsrt, MPL-2.0) with mbedTLS (Apache-2.0) linked in statically.
rem Sources (from the GitHub releases, unpacked by hand) in %LOCALAPPDATA%\FastVideoSenderBuild\srtsrc:
rem   Haivision-srt-899348d = libsrt v1.5.7, mbedtls-3.6.8
rem Needs Visual Studio 18 (MSVC, its CMake and Ninja).
setlocal
set VS=C:\Program Files\Microsoft Visual Studio\18\Community
call "%VS%\VC\Auxiliary\Build\vcvars64.bat" >nul || exit /b 1
set CMAKEDIR=%VS%\Common7\IDE\CommonExtensions\Microsoft\CMake
set PATH=%CMAKEDIR%\CMake\bin;%CMAKEDIR%\Ninja;%PATH%
set SRC=%LOCALAPPDATA%\FastVideoSenderBuild\srtsrc
set WORK=%LOCALAPPDATA%\FastVideoSenderBuild\srtwork
set MBED=%WORK%\mbedtls-install
set OUT=%~dp0srt

cmake -S "%SRC%\mbedtls-3.6.8" -B "%WORK%\mbedtls" -G Ninja -DCMAKE_BUILD_TYPE=Release -DCMAKE_MSVC_RUNTIME_LIBRARY=MultiThreadedDLL -DENABLE_PROGRAMS=OFF -DENABLE_TESTING=OFF -DUSE_SHARED_MBEDTLS_LIBRARY=OFF -DUSE_STATIC_MBEDTLS_LIBRARY=ON -DCMAKE_INSTALL_PREFIX="%MBED%" || exit /b 1
cmake --build "%WORK%\mbedtls" --target install || exit /b 1

cmake -S "%SRC%\Haivision-srt-899348d" -B "%WORK%\srt" -G Ninja -DCMAKE_BUILD_TYPE=Release -DENABLE_APPS=OFF -DENABLE_STATIC=OFF -DENABLE_SHARED=ON -DENABLE_STDCXX_SYNC=ON -DENABLE_ENCRYPTION=ON -DUSE_ENCLIB=mbedtls -DSSL_LIBRARY_DIRS="%MBED%\lib" -DSSL_INCLUDE_DIRS="%MBED%\include" -DSSL_LIBRARIES="%MBED%\lib\mbedtls.lib;%MBED%\lib\mbedx509.lib;%MBED%\lib\mbedcrypto.lib" -DCMAKE_INSTALL_PREFIX="%WORK%\srt-install" || exit /b 1
cmake --build "%WORK%\srt" --target install || exit /b 1

if not exist "%OUT%\bin" mkdir "%OUT%\bin"
if not exist "%OUT%\include" mkdir "%OUT%\include"
copy /y "%WORK%\srt-install\bin\srt.dll" "%OUT%\bin\" >nul || exit /b 1
xcopy /y /e /q "%WORK%\srt-install\include" "%OUT%\include\" >nul
copy /y "%SRC%\Haivision-srt-899348d\LICENSE" "%OUT%\LICENSE-srt-MPL-2.0.txt" >nul
copy /y "%SRC%\mbedtls-3.6.8\LICENSE" "%OUT%\LICENSE-mbedtls-Apache-2.0.txt" >nul
echo srt.dll built: %OUT%\bin\srt.dll
