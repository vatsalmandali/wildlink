; Wild Link installer — build with:  makensis -DVERSION=3.0.0 installer.nsi
;
; One click: it shows only a progress bar, then opens Wild Link.
; "/S" installs silently (used by remote install from the admin's PC).
;
; Besides the program it sets up two scheduled tasks (see tasks.go):
;   WildLinkAgent   runs as SYSTEM and installs updates the admin publishes, silently
;   WildLinkLaunch  starts Wild Link in the background when anyone signs in
Unicode true
!include "MUI2.nsh"

!define APP       "WildLink"
!define TITLE     "Wild Link"
!ifndef VERSION
  !define VERSION "3.0.0"
!endif
!define PUBLISHER "Wildchild Studios"
!define EXE       "WildLink.exe"
!define UNINSTKEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\${APP}"

Name "${TITLE}"
OutFile "WildLink-Setup.exe"
InstallDir "$PROGRAMFILES64\${APP}"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
BrandingText "${TITLE} ${VERSION}"
ShowInstDetails nevershow
ShowUninstDetails nevershow
AutoCloseWindow true

VIProductVersion "${VERSION}.0"
VIAddVersionKey "ProductName" "${TITLE}"
VIAddVersionKey "FileDescription" "${TITLE} Setup"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "ProductVersion" "${VERSION}"
VIAddVersionKey "CompanyName" "${PUBLISHER}"
VIAddVersionKey "LegalCopyright" "${PUBLISHER}"

!define MUI_ICON   "wildlink.ico"
!define MUI_UNICON "wildlink.ico"
!define MUI_INSTFILESPAGE_FINISHHEADER_TEXT "Wild Link is installed"
!define MUI_INSTFILESPAGE_FINISHHEADER_SUBTEXT "It opens in a moment and keeps itself up to date."
!define MUI_PAGE_HEADER_TEXT "Installing Wild Link ${VERSION}"
!define MUI_PAGE_HEADER_SUBTEXT "This takes a few seconds."
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "English"

Section "Install"
  SetShellVarContext all

  ; Stop running copies (the app, the update agent, and the old LAN Chat / WildChat builds).
  nsExec::Exec 'schtasks /end /tn "WildLinkAgent"'
  nsExec::Exec 'taskkill /F /IM ${EXE}'
  nsExec::Exec 'taskkill /F /IM LANChat.exe'
  nsExec::Exec 'taskkill /F /IM WildChat.exe'
  Sleep 1000

  SetOutPath "$INSTDIR"
  Delete "$INSTDIR\WildLink.old*.exe"
  Delete "$INSTDIR\WildLink.new.exe"

  ; A copy that is slow to exit still holds the program file, and a held file can't be
  ; overwritten. Windows does let it be renamed, so move it aside (the next install
  ; deletes it) and never carry on as if the new program had been written.
  SetOverwrite try
  ClearErrors
  File "WildLink.exe"
  IfErrors 0 written
    System::Call 'kernel32::GetTickCount()i.r0'
    Rename "$INSTDIR\${EXE}" "$INSTDIR\WildLink.old-$0.exe"
    ClearErrors
    File "WildLink.exe"
    IfErrors 0 written
      MessageBox MB_ICONSTOP "Wild Link is still running and couldn't be replaced. Restart this computer and run the installer again." /SD IDOK
      SetErrorLevel 2
      Abort
  written:
  SetOverwrite on
  File "wildlink.ico"
  WriteUninstaller "$INSTDIR\Uninstall.exe"

  ; Start menu (searchable from Windows Search) and desktop shortcuts for everyone on this PC
  CreateShortcut "$SMPROGRAMS\${TITLE}.lnk" "$INSTDIR\${EXE}" "" "$INSTDIR\wildlink.ico" 0
  CreateShortcut "$DESKTOP\${TITLE}.lnk"    "$INSTDIR\${EXE}" "" "$INSTDIR\wildlink.ico" 0

  ; Firewall: allow Wild Link (chat 47821, discovery 47822, updates 47823) on every network type
  nsExec::Exec 'netsh advfirewall firewall delete rule name="${APP}"'
  nsExec::Exec 'netsh advfirewall firewall add rule name="${APP}" dir=in action=allow program="$INSTDIR\${EXE}" enable=yes profile=any'

  ; Apps & features entry
  WriteRegStr   HKLM "${UNINSTKEY}" "DisplayName"     "${TITLE}"
  WriteRegStr   HKLM "${UNINSTKEY}" "DisplayVersion"  "${VERSION}"
  WriteRegStr   HKLM "${UNINSTKEY}" "Publisher"       "${PUBLISHER}"
  WriteRegStr   HKLM "${UNINSTKEY}" "DisplayIcon"     "$INSTDIR\wildlink.ico"
  WriteRegStr   HKLM "${UNINSTKEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr   HKLM "${UNINSTKEY}" "UninstallString" '"$INSTDIR\Uninstall.exe"'
  WriteRegStr   HKLM "${UNINSTKEY}" "QuietUninstallString" '"$INSTDIR\Uninstall.exe" /S'
  WriteRegDWORD HKLM "${UNINSTKEY}" "NoModify" 1
  WriteRegDWORD HKLM "${UNINSTKEY}" "NoRepair" 1
  WriteRegDWORD HKLM "${UNINSTKEY}" "EstimatedSize" 12000

  ; Old auto-start entries (Wild Link now starts through the sign-in task)
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "LANChat"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "WildChat"

  ; Background tasks: the update agent and start-at-sign-in
  nsExec::ExecToLog '"$INSTDIR\${EXE}" --install-tasks'
  Pop $0
  nsExec::Exec 'schtasks /run /tn "WildLinkAgent"'

  ; Open Wild Link for whoever is signed in. A silent (remote) install runs as SYSTEM,
  ; so it goes through the sign-in task; a normal install goes through Explorer so the
  ; app runs as the person, not as administrator.
  IfSilent 0 interactive
    nsExec::Exec 'schtasks /run /tn "WildLinkLaunch"'
    Goto done
  interactive:
    Exec '"$WINDIR\explorer.exe" "$INSTDIR\${EXE}"'
  done:
SectionEnd

Section "Uninstall"
  SetShellVarContext all
  nsExec::Exec '"$INSTDIR\${EXE}" --uninstall-tasks'
  nsExec::Exec 'taskkill /F /IM ${EXE}'
  Sleep 1000
  Delete "$SMPROGRAMS\${TITLE}.lnk"
  Delete "$SMPROGRAMS\WildChat.lnk"
  Delete "$DESKTOP\${TITLE}.lnk"
  Delete "$DESKTOP\WildChat.lnk"
  Delete "$INSTDIR\${EXE}"
  Delete "$INSTDIR\WildLink.old*.exe"
  Delete "$INSTDIR\WildLink.new.exe"
  Delete "$INSTDIR\wildlink.ico"
  Delete "$INSTDIR\Uninstall.exe"
  RMDir "$INSTDIR"
  RMDir /r "$APPDATA\${APP}" ; with "all" context this is C:\ProgramData (the update agent's data)
  nsExec::Exec 'netsh advfirewall firewall delete rule name="${APP}"'
  DeleteRegKey HKLM "${UNINSTKEY}"
  DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "${APP}"

  SetShellVarContext current
  MessageBox MB_YESNO|MB_ICONQUESTION|MB_DEFBUTTON2 "Also delete your Wild Link chat history and settings?$\r$\n$\r$\nFiles you received in Downloads\WildLink Files are kept either way." /SD IDNO IDNO keep
    RMDir /r "$APPDATA\${APP}"
  keep:
SectionEnd
