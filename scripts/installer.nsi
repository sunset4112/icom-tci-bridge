Unicode true

Name "基阳桥接器"
OutFile "../dist/基阳桥接器-Windows-x64-Setup.exe"
InstallDir "$LOCALAPPDATA\Programs\JiyangBridge"
RequestExecutionLevel user

Icon "../assets/app.ico"
UninstallIcon "../assets/app.ico"

Page directory
Page instfiles

Section "Main"
  SetOutPath "$INSTDIR"
  File "../dist/Windows/基阳桥接器.exe"
  File "../dist/Windows/icom-tci-bridge-core.exe"
  File "../dist/Windows/config.example.json"
  File "../dist/Windows/使用说明.txt"

  CreateDirectory "$SMPROGRAMS\基阳桥接器"
  CreateShortCut "$SMPROGRAMS\基阳桥接器\基阳桥接器.lnk" "$INSTDIR\基阳桥接器.exe" "" "$INSTDIR\基阳桥接器.exe" 0
  CreateShortCut "$SMPROGRAMS\基阳桥接器\卸载基阳桥接器.lnk" "$INSTDIR\Uninstall.exe"
  CreateShortCut "$DESKTOP\基阳桥接器.lnk" "$INSTDIR\基阳桥接器.exe" "" "$INSTDIR\基阳桥接器.exe" 0

  WriteUninstaller "$INSTDIR\Uninstall.exe"
SectionEnd

Section "Uninstall"
  Delete "$DESKTOP\基阳桥接器.lnk"
  Delete "$SMPROGRAMS\基阳桥接器\基阳桥接器.lnk"
  Delete "$SMPROGRAMS\基阳桥接器\卸载基阳桥接器.lnk"
  RMDir "$SMPROGRAMS\基阳桥接器"

  Delete "$INSTDIR\基阳桥接器.exe"
  Delete "$INSTDIR\icom-tci-bridge-core.exe"
  Delete "$INSTDIR\config.example.json"
  Delete "$INSTDIR\使用说明.txt"
  Delete "$INSTDIR\Uninstall.exe"
  RMDir "$INSTDIR"
SectionEnd
