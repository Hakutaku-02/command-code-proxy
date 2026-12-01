; cmdc-proxy Windows 11 安装器
;
; 设计要点：
; 1. 安装版写 %LocalAppData%\Programs\cmdc-proxy，无需管理员权限，卸载干净。
; 2. 账号池等在 %AppData%\cmdc-pak（Go 的 os.UserConfigDir），卸载时保留，避免误删凭据。
; 3. 不写开机自启键；AutoStartProxy 只控制启动后是否自动开代理。
; 4. 升级时先要求关闭正在运行的程序，避免文件占用导致安装失败。
; 5. 对外显示名（APP_DISPLAY_NAME）与安装路径/注册表键（APP_NAME）分离：
;    改品牌只动显示名，老用户升级时安装目录与数据目录不变，不影响账号。

Unicode true

!include "MUI2.nsh"
!include "LogicLib.nsh"
!include "FileFunc.nsh"

; ---- 构建期注入 ----
!ifndef APP_VERSION
  !define APP_VERSION "0.0.0"
!endif
!ifndef SOURCE_EXE
  !error "SOURCE_EXE 未定义，请通过 /DSOURCE_EXE=... 传入已编译的安装版 exe"
!endif
!ifndef ICON_FILE
  !error "ICON_FILE 未定义，请通过 /DICON_FILE=... 传入 .ico"
!endif

!define APP_NAME "cmdc-proxy"
!define APP_DISPLAY_NAME "Command Code 本地网关"
!define APP_PUBLISHER "cmdc-proxy"
!define APP_EXE "cmdc-proxy.exe"
!define APP_REGKEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\cmdc-proxy"
!define APP_DATA_DIR "$APPDATA\cmdc-pak"

Name "${APP_DISPLAY_NAME}"
OutFile "${OUTPUT_EXE}"
InstallDir "$LOCALAPPDATA\Programs\${APP_NAME}"
InstallDirRegKey HKCU "Software\${APP_NAME}" "InstallDir"
RequestExecutionLevel user
SetCompressor /SOLID lzma

; ---- 版本信息 ----
VIProductVersion "${APP_VERSION}.0"
VIAddVersionKey /LANG=2052 "ProductName" "${APP_DISPLAY_NAME}"
VIAddVersionKey /LANG=2052 "FileDescription" "${APP_DISPLAY_NAME} 安装程序"
VIAddVersionKey /LANG=2052 "FileVersion" "${APP_VERSION}"
VIAddVersionKey /LANG=2052 "ProductVersion" "${APP_VERSION}"
VIAddVersionKey /LANG=2052 "LegalCopyright" ""

; ---- 界面 ----
!define MUI_ABORTWARNING
!define MUI_ICON "${ICON_FILE}"
!define MUI_UNICON "${ICON_FILE}"
!define MUI_FINISHPAGE_RUN "$INSTDIR\${APP_EXE}"
!define MUI_FINISHPAGE_RUN_TEXT "立即启动 ${APP_DISPLAY_NAME}"

!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "SimpChinese"

; ---- 安装 ----
Section "Install"
  ; 先检测并结束占用中的旧进程，避免覆盖失败
  nsExec::Exec 'taskkill /F /IM ${APP_EXE}'
  Pop $0
  Sleep 500

  SetOutPath "$INSTDIR"
  File "/oname=${APP_EXE}" "${SOURCE_EXE}"
  File "/oname=${APP_NAME}.ico" "${ICON_FILE}"

  WriteUninstaller "$INSTDIR\uninstall.exe"

  ; 清理旧显示名留下的快捷方式与开始菜单目录，避免升级后残留「Command Code 本地网关」
  Delete "$SMPROGRAMS\Command Code 本地网关\Command Code 本地网关.lnk"
  Delete "$SMPROGRAMS\Command Code 本地网关\卸载 Command Code 本地网关.lnk"
  RMDir "$SMPROGRAMS\Command Code 本地网关"
  Delete "$DESKTOP\Command Code 本地网关.lnk"

  ; 快捷方式
  CreateDirectory "$SMPROGRAMS\${APP_DISPLAY_NAME}"
  CreateShortcut "$SMPROGRAMS\${APP_DISPLAY_NAME}\${APP_DISPLAY_NAME}.lnk" "$INSTDIR\${APP_EXE}" "" "$INSTDIR\${APP_EXE}" 0
  CreateShortcut "$SMPROGRAMS\${APP_DISPLAY_NAME}\卸载 ${APP_DISPLAY_NAME}.lnk" "$INSTDIR\uninstall.exe"
  CreateShortcut "$DESKTOP\${APP_DISPLAY_NAME}.lnk" "$INSTDIR\${APP_EXE}" "" "$INSTDIR\${APP_EXE}" 0

  ; 注册信息
  WriteRegStr HKCU "Software\${APP_NAME}" "InstallDir" "$INSTDIR"
  WriteRegStr HKCU "${APP_REGKEY}" "DisplayName" "${APP_DISPLAY_NAME}"
  WriteRegStr HKCU "${APP_REGKEY}" "DisplayIcon" "$INSTDIR\${APP_EXE}"
  WriteRegStr HKCU "${APP_REGKEY}" "DisplayVersion" "${APP_VERSION}"
  WriteRegStr HKCU "${APP_REGKEY}" "Publisher" "${APP_PUBLISHER}"
  WriteRegStr HKCU "${APP_REGKEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKCU "${APP_REGKEY}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegStr HKCU "${APP_REGKEY}" "QuietUninstallString" '"$INSTDIR\uninstall.exe" /S'
  WriteRegDWORD HKCU "${APP_REGKEY}" "NoModify" 1
  WriteRegDWORD HKCU "${APP_REGKEY}" "NoRepair" 1

  ${GetSize} "$INSTDIR" "/S=0K" $0 $1 $2
  IntFmt $0 "0x%08X" $0
  WriteRegDWORD HKCU "${APP_REGKEY}" "EstimatedSize" "$0"
SectionEnd

; ---- 卸载 ----
Section "Uninstall"
  nsExec::Exec 'taskkill /F /IM ${APP_EXE}'
  Pop $0
  Sleep 500

  Delete "$INSTDIR\${APP_EXE}"
  Delete "$INSTDIR\${APP_NAME}.ico"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"

  Delete "$SMPROGRAMS\${APP_DISPLAY_NAME}\${APP_DISPLAY_NAME}.lnk"
  Delete "$SMPROGRAMS\${APP_DISPLAY_NAME}\卸载 ${APP_DISPLAY_NAME}.lnk"
  RMDir "$SMPROGRAMS\${APP_DISPLAY_NAME}"
  Delete "$DESKTOP\${APP_DISPLAY_NAME}.lnk"

  DeleteRegKey HKCU "${APP_REGKEY}"
  DeleteRegKey HKCU "Software\${APP_NAME}"

  ; 保留 ${APP_DATA_DIR}（账号池与凭据），仅提示用户
  MessageBox MB_YESNO|MB_ICONQUESTION "是否同时删除本机账号池与配置？$\r$\n位置：${APP_DATA_DIR}$\r$\n$\r$\n选择「否」可保留账号，下次安装继续使用。" IDNO KeepData
  RMDir /r "${APP_DATA_DIR}"
  KeepData:
SectionEnd
