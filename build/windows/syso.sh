#!/usr/bin/env bash
# syso 以 mingw-w64 windres 生成 Windows 桌面版 COFF 资源文件，替代安装编译 wails3 CLI
# 用法：build/windows/syso.sh <版本号(如 0.2.3 或 0.0.0)> <输出 .syso 路径>
set -euo pipefail
ver=$1
output=$2
core="${ver%%-*}"
IFS='.' read -r v1 v2 v3 v4 _ <<< "${core}.0.0.0"
v1=${v1:-0}; v2=${v2:-0}; v3=${v3:-0}; v4=${v4:-0}
quad="${v1}.${v2}.${v3}.${v4}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cp build/windows/icon.ico "$work/icon.ico"
sed "s/version=\"0\.0\.0\"/version=\"${quad}\"/g" build/windows/wails.exe.manifest > "$work/wails.exe.manifest"

cat > "$work/gemini-web2api.rc" <<EOF
#include <winver.h>
LANGUAGE 0, 0
3 ICON "icon.ico"
1 24 "wails.exe.manifest"
1 VERSIONINFO
FILEVERSION ${v1},${v2},${v3},${v4}
PRODUCTVERSION ${v1},${v2},${v3},${v4}
FILEFLAGSMASK 0x3fL
FILEFLAGS 0x0L
FILEOS VOS_NT_WINDOWS32
FILETYPE VFT_APP
FILESUBTYPE 0x0L
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "000004b0"
    BEGIN
      VALUE "Comments", "Gemini-Web2API\0"
      VALUE "CompanyName", "Mag1cFall\0"
      VALUE "FileDescription", "Gemini Web API proxy and desktop console\0"
      VALUE "FileVersion", "${ver}\0"
      VALUE "LegalCopyright", "Copyright (c) 2026 Mag1cFall\0"
      VALUE "OriginalFilename", "gemini-web2api.exe\0"
      VALUE "ProductName", "Gemini-Web2API\0"
      VALUE "ProductVersion", "${ver}\0"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x0000, 1200
  END
END
EOF

"${WINDRES:-x86_64-w64-mingw32-windres}" -O coff -F pe-x86-64 "$work/gemini-web2api.rc" -o "$output"
