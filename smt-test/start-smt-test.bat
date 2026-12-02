@echo off
rem Double-click to start the Aico Link SMT test station on Windows (untested).
cd /d "%~dp0"
if not exist .venv\Scripts\python.exe (
    echo Creating the Python environment...
    py -3 -m venv .venv 2>nul || python -m venv .venv || goto failed
)
.venv\Scripts\python.exe -m pip install --disable-pip-version-check -q -r requirements.txt || goto failed
.venv\Scripts\python.exe -m smt_test %*
goto end
:failed
echo Starting the test station failed.
pause
:end
