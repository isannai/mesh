@echo off
setlocal

REM ===========================================================================
REM  build\windows\mesh.bat  <version>
REM
REM  iSANN Mesh app build (Windows). Self-contained zips under
REM  build\windows\out-mesh\ :
REM    station-windows-amd64.zip  mesh.json + bin\station.exe + conf\station.json
REM    probe-windows-amd64.zip    mesh.json + bin\probe.exe + conf + README.md
REM
REM  control and chatbot are not built or released any more (2026-11-04).
REM  Their sources (cmd/, apps/, web/control) stay in the repo.
REM
REM  Version via ldflags. REQUIRED.
REM  mesh.json is packed with its "version" set to <ver> (build\stamp-mesh-json.ps1), not the 0.1.0 placeholder.
REM    usage:  build\windows\mesh.bat 0.1.1
REM ===========================================================================

if not "%~1"=="" goto :have_version
echo ERROR: version required ^(no build^).
echo   usage:  build\windows\mesh.bat ^<version^>
exit /b 1

:have_version
set "VER=%~1"
cd /d "%~dp0..\.."

set GOOS=windows
set GOARCH=amd64
set CGO_ENABLED=0

REM Station/ProbeVersion live in pkg/setup, pulled from GLink via the module
REM replace; ldflags target the real import path so -X resolves as in GLink.
set "PKG=github.com/isannai/mesh/pkg/setup"
set "LDFLAGS=-X %PKG%.StationVersion=%VER% -X %PKG%.ProbeVersion=%VER%"

set "OUT=build\windows\out-mesh"

if exist "%OUT%" rmdir /s /q "%OUT%"
mkdir "%OUT%"

REM build\out\windows\ is the bare-binary tree an operator copies from.
REM Refreshed on every packaged build so it cannot go stale behind the zips.
set "FLAT=build\out\windows"
if not exist "%FLAT%" mkdir "%FLAT%"

echo === iSANN mesh build   v%VER%   (windows/amd64) ===
echo.

echo [1/2] station (mesh, zip)...
set "STN=%OUT%\station"
mkdir "%STN%\bin"
mkdir "%STN%\conf"
go build -ldflags "%LDFLAGS%" -o "%STN%\bin\station.exe" ./cmd/station/
if errorlevel 1 goto :error
copy /Y "%STN%\bin\station.exe" "%FLAT%\" >nul
if errorlevel 1 goto :error
REM conf 는 디렉터리 통째로. 파일명을 하나 박아두면 두 번째 conf 를 추가하는 순간
REM 조용히 누락된다 — errorlevel 도 안 뜬다. chatbot 이 원래 이 방식이었다.
xcopy /E /I /Y /Q "apps\station\conf" "%STN%\conf" >nul
if errorlevel 1 goto :error
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0..\stamp-mesh-json.ps1" -Src "apps\station\mesh.json" -Dst "%STN%\mesh.json" -Version "%VER%"
if errorlevel 1 goto :error
powershell -NoProfile -Command "Compress-Archive -Path '%STN%\*' -DestinationPath '%OUT%\station-windows-amd64.zip' -Force"
if errorlevel 1 goto :error

echo [2/2] probe (mesh, zip)...
REM The faucet prober. No isannd.servers - it only dials out, so unlike
REM station it opens no public listener.
set "PRB=%OUT%\probe"
mkdir "%PRB%\bin"
mkdir "%PRB%\conf"
go build -ldflags "%LDFLAGS%" -o "%PRB%\bin\probe.exe" ./cmd/probe/
if errorlevel 1 goto :error
copy /Y "%PRB%\bin\probe.exe" "%FLAT%\" >nul
if errorlevel 1 goto :error
REM conf 는 디렉터리 통째로. 파일명을 하나 박아두면 두 번째 conf 를 추가하는 순간
REM 조용히 누락된다 — errorlevel 도 안 뜬다. chatbot 이 원래 이 방식이었다.
xcopy /E /I /Y /Q "apps\probe\conf" "%PRB%\conf" >nul
if errorlevel 1 goto :error
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0..\stamp-mesh-json.ps1" -Src "apps\probe\mesh.json" -Dst "%PRB%\mesh.json" -Version "%VER%"
if errorlevel 1 goto :error
copy /Y "apps\probe\README.md" "%PRB%\" >nul
if errorlevel 1 goto :error
powershell -NoProfile -Command "Compress-Archive -Path '%PRB%\*' -DestinationPath '%OUT%\probe-windows-amd64.zip' -Force"
if errorlevel 1 goto :error

echo.
echo ===========================================================================
echo  mesh build complete   v%VER%   at   %OUT%\
echo    station-windows-amd64.zip  (mesh + bin + conf)
echo    probe-windows-amd64.zip    (mesh + bin + conf)
echo ===========================================================================
goto :end

:error
echo.
echo *** BUILD FAILED ***
exit /b 1

:end
endlocal
