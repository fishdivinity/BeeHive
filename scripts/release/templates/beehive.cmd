@echo off
setlocal
set "BEEHIVE_ROOT=%~dp0"
if "%BEEHIVE_ROOT:~-1%"=="\" set "BEEHIVE_ROOT=%BEEHIVE_ROOT:~0,-1%"

if not defined DATA_DIR set "DATA_DIR=%BEEHIVE_ROOT%\data"
if not defined WEB_STATIC_DIR set "WEB_STATIC_DIR=%BEEHIVE_ROOT%\web"
set "BEEHIVE_DATA_FOR_URL=%DATA_DIR:\=/%"
if not defined DATABASE_URL set "DATABASE_URL=sqlite:///%BEEHIVE_DATA_FOR_URL%/beecount.db"
if not defined ATTACHMENT_STORAGE_DIR set "ATTACHMENT_STORAGE_DIR=%DATA_DIR%\attachments"
if not defined BACKUP_STORAGE_DIR set "BACKUP_STORAGE_DIR=%DATA_DIR%\backups"
if not defined BACKUP_STAGING_DIR set "BACKUP_STAGING_DIR=%DATA_DIR%\backup-staging"
if not defined RESTORE_DIR set "RESTORE_DIR=%DATA_DIR%\restore"
if not defined RAG_INDEX_CACHE_DIR set "RAG_INDEX_CACHE_DIR=%DATA_DIR%\rag-index"
if not defined RCLONE_CONFIG_PATH set "RCLONE_CONFIG_PATH=%DATA_DIR%\rclone.conf"
if not defined TMPDIR set "TMPDIR=%DATA_DIR%\tmp"
if not defined APP_ENV set "APP_ENV=production"

if not exist "%DATA_DIR%" mkdir "%DATA_DIR%"
if not exist "%DATA_DIR%\tmp" mkdir "%DATA_DIR%\tmp"
cd /d "%BEEHIVE_ROOT%"

if not "%~1"=="" goto direct
where powershell.exe >nul 2>&1
if errorlevel 1 goto direct
powershell.exe -NoLogo -NoProfile -ExecutionPolicy Bypass -File "%~dp0beehive.ps1"
exit /b %ERRORLEVEL%

:direct
"%BEEHIVE_ROOT%\beehive.exe" %*
exit /b %ERRORLEVEL%
