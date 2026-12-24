!ifndef VERSION
  !define VERSION "0.0.0"
!endif

SetCompressor zlib

!ifndef PE_VERSION
  !define PE_VERSION "0.0.0.0"
!endif

!ifndef BINARY_DIR
  !define BINARY_DIR "."
!endif
!ifndef OUTPUT_FILE
  !define OUTPUT_FILE "focusd_setup.exe"
!endif

!include "MUI2.nsh"
!include "nsDialogs.nsh"

; Everything focusd touches is per-user: the install dir under %APPDATA%, HKCU
; registry, and the user PATH. No elevation is needed or wanted.
RequestExecutionLevel user

!define APP_PUBLISHER "0xarchit"
!define APP_URL "https://github.com/0xarchit/Focusd"
VIProductVersion "${PE_VERSION}"
VIAddVersionKey "CompanyName" "${APP_PUBLISHER}"
VIAddVersionKey "FileDescription" "Focusd Installer"
VIAddVersionKey "FileVersion" "${PE_VERSION}"
VIAddVersionKey "LegalCopyright" "Copyright (c) 2026 0xArchit"
VIAddVersionKey "OriginalFilename" "focusd_setup.exe"
VIAddVersionKey "ProductName" "Focusd"
VIAddVersionKey "ProductVersion" "${VERSION}"

Name "Focusd"
OutFile "${OUTPUT_FILE}"
InstallDir "$APPDATA\focusd"

Var IsUpgrade
Var StartAtSignIn
Var LaunchAfterInstall
Var StartAtSignInCheckbox
Var LaunchAfterInstallCheckbox

!define UNINST_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\Focusd"

; Interface Settings
!define MUI_ABORTWARNING
!define MUI_ICON "assets\focusd.ico"
!define MUI_UNICON "assets\focusd.ico"

; Pages
!insertmacro MUI_PAGE_WELCOME
Page custom StartupOptions StartupOptionsLeave
; No install-directory page: everything is pinned to $APPDATA\focusd. A custom
; directory produced duplicate binaries and a mismatched PATH entry (issue #18).
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_WELCOME
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_UNPAGE_FINISH

; Languages
!insertmacro MUI_LANGUAGE "English"

Function .onInit
  StrCpy $IsUpgrade "0"
  StrCpy $StartAtSignIn ${BST_UNCHECKED}
  StrCpy $LaunchAfterInstall ${BST_UNCHECKED}

  IfFileExists "$INSTDIR\focusd.exe" existing_install
  IfFileExists "$INSTDIR\focusd_daemon.exe" existing_install
  ReadRegStr $0 HKCU "${UNINST_KEY}" "UninstallString"
  ClearErrors
  StrCmp $0 "" done
  existing_install:
    StrCpy $IsUpgrade "1"
    StrCpy $LaunchAfterInstall ${BST_CHECKED}
  done:
FunctionEnd

Function StartupOptions
  StrCmp $IsUpgrade "1" skip
  !insertmacro MUI_HEADER_TEXT "Startup options" "Choose when Focusd begins tracking."
  nsDialogs::Create 1018
  Pop $0
  StrCmp $0 "error" skip

  ${NSD_CreateCheckbox} 0 0 100% 12u "Start Focusd when I &sign in"
  Pop $StartAtSignInCheckbox
  ${NSD_SetState} $StartAtSignInCheckbox $StartAtSignIn

  ${NSD_CreateCheckbox} 0 20u 100% 12u "&Launch Focusd after setup finishes"
  Pop $LaunchAfterInstallCheckbox
  ${NSD_SetState} $LaunchAfterInstallCheckbox $LaunchAfterInstall

  nsDialogs::Show
  Return
  skip:
    Abort
FunctionEnd

Function StartupOptionsLeave
  ${NSD_GetState} $StartAtSignInCheckbox $StartAtSignIn
  ${NSD_GetState} $LaunchAfterInstallCheckbox $LaunchAfterInstall
FunctionEnd

; Bundle the new control protocol even when replacing an older CLI. This helper
; is named differently so scoped focusd.exe exit checks cannot count themselves.
!macro PrepareFocusdProcesses options
  InitPluginsDir
  ClearErrors
  File /oname=$PLUGINSDIR\focusd-control.exe "${BINARY_DIR}\focusd.exe"
  IfErrors shutdown_failed
  DetailPrint "Waiting for Focusd terminals and daemon to exit gracefully..."
  ClearErrors
  ExecWait '"$PLUGINSDIR\focusd-control.exe" shutdown-clients --install-dir "$INSTDIR" ${options}' $0
  IfErrors shutdown_failed
  StrCmp $0 "0" shutdown_ready
  StrCmp $0 "3" tracking_restart_needed
  StrCmp $0 "4" shutdown_with_warning
  StrCmp $0 "5" tracking_restored
  shutdown_failed:
    DetailPrint "Focusd could not shut down safely. Close all Focusd terminals and stop the daemon manually, then retry. Older versions must be stopped manually."
    IfSilent +2
      MessageBox MB_OK|MB_ICONEXCLAMATION "Focusd could not shut down safely. Close all Focusd terminals and stop the daemon manually, then retry. Older versions must be stopped manually."
    SetErrorLevel 2
    Abort
  tracking_restart_needed:
    DetailPrint "Focusd did not make installation changes. If tracking stops, run focusd start after the old daemon exits."
    IfSilent +2
      MessageBox MB_OK|MB_ICONEXCLAMATION "Focusd did not make installation changes. If tracking stops, run focusd start after the old daemon exits."
    SetErrorLevel 2
    Abort
  tracking_restored:
    DetailPrint "Focusd did not make installation changes. Tracking was restored. Run focusd stop, wait for the daemon to exit, then retry setup."
    IfSilent +2
      MessageBox MB_OK|MB_ICONEXCLAMATION "Focusd did not make installation changes. Tracking was restored. Run focusd stop, wait for the daemon to exit, then retry setup."
    SetErrorLevel 2
    Abort
  shutdown_with_warning:
    DetailPrint "Focusd shut down with a tracking warning. Some recent activity may be missing."
    IfSilent +2
      MessageBox MB_OK|MB_ICONEXCLAMATION "Focusd shut down with a tracking warning. Some recent activity may be missing."
  shutdown_ready:
!macroend

Section "Install"
  !insertmacro PrepareFocusdProcesses ""
  SetOutPath "$INSTDIR"

  File "${BINARY_DIR}\focusd.exe"
  File "${BINARY_DIR}\focusd_daemon.exe"

  ; Upgrades leave the existing startup entry or legacy shortcut alone.
  StrCmp $StartAtSignIn ${BST_CHECKED} 0 skip_autostart
    ClearErrors
    ExecWait '"$INSTDIR\focusd.exe" autostart enable' $0
    IfErrors autostart_failed
    StrCmp $0 "0" skip_autostart
  autostart_failed:
    DetailPrint "WARNING: could not enable sign-in startup. Run 'focusd autostart enable' to retry."
  skip_autostart:

  ; Add to user PATH environment variable.
  ; PATH is owned solely by "focusd.exe path enable" so there is one
  ; implementation. Two independent implementations caused issue #18, where
  ; install and uninstall overwrote or cleared the user's PATH.
  DetailPrint "Adding focusd to your user PATH..."
  IfFileExists "$INSTDIR\focusd.exe" 0 skip_path_enable
    ExecWait '"$INSTDIR\focusd.exe" path enable' $0
    StrCmp $0 "0" +2
      DetailPrint "WARNING: could not add focusd to PATH (exit code $0). Run 'focusd path enable' manually."
  skip_path_enable:

  ; Write registry keys for Windows Add/Remove Programs (uninstaller)
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayName" "Focusd Screen Time Tracker"
  WriteRegStr HKCU "${UNINST_KEY}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegStr HKCU "${UNINST_KEY}" "QuietUninstallString" '"$INSTDIR\uninstall.exe" /S'
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKCU "${UNINST_KEY}" "Publisher" "${APP_PUBLISHER}"
  WriteRegStr HKCU "${UNINST_KEY}" "URLInfoAbout" "${APP_URL}"
  WriteRegStr HKCU "${UNINST_KEY}" "DisplayIcon" '"$INSTDIR\focusd.exe"'

  WriteUninstaller "$INSTDIR\uninstall.exe"

  StrCmp $LaunchAfterInstall ${BST_CHECKED} 0 skip_launch
    DetailPrint "Starting Focusd daemon..."
    ClearErrors
    Exec '"$INSTDIR\focusd_daemon.exe"'
    IfErrors 0 skip_launch
      DetailPrint "WARNING: could not start the daemon. Run 'focusd start' to retry."
  skip_launch:
SectionEnd

Section "Uninstall"
  !insertmacro PrepareFocusdProcesses "--uninstall"

  ; Remove from user PATH while the exe still exists. focusd.exe owns the
  ; logic; see the install section.
  IfFileExists "$INSTDIR\focusd.exe" 0 skip_path_disable
    ExecWait '"$INSTDIR\focusd.exe" path disable' $0
    StrCmp $0 "0" path_disable_succeeded
    DetailPrint "WARNING: could not remove focusd from PATH (exit code $0). The PATH backup is retained for recovery."
    Goto skip_path_disable
  path_disable_succeeded:
    DeleteRegValue HKCU "Environment" "Path.focusd-backup"
  skip_path_disable:

  Delete "$INSTDIR\focusd.exe"
  Delete "$INSTDIR\focusd_daemon.exe"
  Delete "$INSTDIR\focusd-toast.png"
  Delete "$INSTDIR\focusd_start.vbs"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "focusd"
  Delete "$SMSTARTUP\Focus Daemon.lnk"
  Delete "$INSTDIR\uninstall.exe"

  ; Remove registry uninstall keys
  DeleteRegKey HKCU "${UNINST_KEY}"
  DeleteRegKey HKCU "Software\Classes\AppUserModelId\Focusd.Desktop"

  ; $INSTDIR also holds focusd.db and config.json, which is the user's tracking
  ; history. It is deliberately not removed, so uninstall and reinstall keep the
  ; data. The directory is only removable once it is empty anyway.
  RMDir "$INSTDIR"
SectionEnd

