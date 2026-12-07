@echo off
rem Double-click to start the Aico Link SMT test station on Windows. The first
rem start creates .venv and installs requirements.txt; later starts reinstall
rem only when requirements.txt changes. Messages stay ASCII: cmd.exe reads
rem this file in the console code page.
setlocal
cd /d "%~dp0"
set PYTHONUTF8=1

if exist .venv\Scripts\python.exe goto venv_ready
set PYTHON=
for %%V in (3.13 3.12 3.11 3.10) do (
    if not defined PYTHON (
        py -%%V -c "import sys" >nul 2>&1 && set PYTHON=py -%%V
    )
)
if not defined PYTHON (
    python -c "import sys; sys.exit(0 if sys.version_info >= (3, 10) else 1)" >nul 2>&1 && set PYTHON=python
)
if not defined PYTHON (
    echo Python 3.10 or newer is required: install it from python.org, then start again.
    goto failed
)
echo Creating the Python environment with %PYTHON% ...
%PYTHON% -m venv .venv || goto failed

:venv_ready
for /f "usebackq delims=" %%H in (`.venv\Scripts\python.exe -c "import hashlib; print(hashlib.sha256(open('requirements.txt', 'rb').read()).hexdigest())"`) do set WANTED=%%H
set INSTALLED=
if exist .venv\.deps-installed set /p INSTALLED=<.venv\.deps-installed
if not "%INSTALLED%"=="%WANTED%" (
    echo Installing the Python packages, which needs network access once ...
    .venv\Scripts\python.exe -m pip install --disable-pip-version-check -q -r requirements.txt || goto failed
    >.venv\.deps-installed echo %WANTED%
)
.venv\Scripts\python.exe -m smt_test %*
if errorlevel 1 goto failed
goto end

:failed
echo.
echo The test station stopped with an error. Press any key to close this window.
pause >nul
:end
endlocal
