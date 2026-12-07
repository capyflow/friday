#!/usr/bin/env python3
"""生成应用更新清单 latest.json（见 docs/APP-UPDATE.md）。

用法（在仓库根目录）：

    python3 scripts/release-manifest.py v0.7.8 \
        --dmg desktop/src-tauri/target/release/bundle/dmg/Friday_0.7.8_aarch64.dmg \
        --apk android/Friday-mobile-v0.7.8.apk \
        --notes-file release-notes.md \
        --out dist/latest.json

只做三件事：校验文件名与版本、算 sha256/size、写清单。上传与发布仍交给 gh。
换 S3/OSS 时加 --base-url，资产地址会写成该前缀下的相对文件名。
"""

import argparse
import datetime as dt
import hashlib
import json
import os
import re
import sys
from pathlib import Path

DEFAULT_REPO = "capyflow/friday"
VERSION_RE = re.compile(r"^(\d+)\.(\d+)\.(\d+)$")
DMG_RE = re.compile(r"^Friday_(\d+\.\d+\.\d+)_(aarch64|x86_64)\.dmg$")
APK_RE = re.compile(r"^Friday-mobile-v(\d+\.\d+\.\d+)\.apk$")


def die(msg: str):
    print(f"错误: {msg}", file=sys.stderr)
    raise SystemExit(1)


def parse_version(raw: str) -> tuple[str, tuple[int, int, int]]:
    ver = raw.strip()
    if ver.startswith("v"):
        ver = ver[1:]
    m = VERSION_RE.match(ver)
    if not m:
        die(f"版本号 {raw!r} 不是 vX.Y.Z 形式")
    return ver, (int(m.group(1)), int(m.group(2)), int(m.group(3)))


def version_code(parts: tuple[int, int, int]) -> int:
    # 与 Android 的 versionCode 规则一致：major*10000 + minor*100 + patch。
    return parts[0] * 10000 + parts[1] * 100 + parts[2]


def sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def asset_entry(path: Path, version: str, repo: str, base_url: str) -> dict:
    if not path.is_file():
        die(f"文件不存在：{path}")
    size = path.stat().st_size
    if size <= 0:
        die(f"文件是空的：{path}")
    name = path.name
    if version not in name:
        die(f"文件名里没有版本 {version}：{name}")
    url = (
        f"{base_url.rstrip('/')}/{name}"
        if base_url
        else f"https://github.com/{repo}/releases/download/v{version}/{name}"
    )
    return {"name": name, "url": url, "size": size, "sha256": sha256(path)}


def main() -> None:
    p = argparse.ArgumentParser(description="生成 Friday 的 latest.json")
    p.add_argument("version", help="版本号，如 v0.7.8")
    p.add_argument("--dmg", help="macOS dmg 路径（Friday_<ver>_<arch>.dmg）")
    p.add_argument("--apk", help="Android APK 路径（Friday-mobile-v<ver>.apk）")
    p.add_argument("--repo", default=DEFAULT_REPO, help=f"GitHub 仓库（默认 {DEFAULT_REPO}）")
    p.add_argument("--base-url", default="", help="资产前缀（S3/OSS/CDN 用），留空走 GitHub Release")
    p.add_argument("--notes", default="", help="更新说明（短文本）")
    p.add_argument("--notes-file", default="", help="从文件读更新说明")
    p.add_argument("--published-at", default="", help="发布时间（默认当前 UTC）")
    p.add_argument("--out", default="dist/latest.json", help="输出路径")
    args = p.parse_args()

    version, parts = parse_version(args.version)
    if not args.dmg and not args.apk:
        die("至少提供 --dmg 或 --apk")
    if args.notes and args.notes_file:
        die("--notes 与 --notes-file 只能给一个")

    notes = args.notes
    if args.notes_file:
        nf = Path(args.notes_file)
        if not nf.is_file():
            die(f"更新说明文件不存在：{nf}")
        notes = nf.read_text(encoding="utf-8").strip()

    published_at = args.published_at.strip()
    if not published_at:
        published_at = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")

    assets: dict[str, dict] = {}
    if args.dmg:
        dmg = Path(args.dmg)
        m = DMG_RE.match(dmg.name)
        if not m:
            die(f"dmg 文件名应形如 Friday_{version}_aarch64.dmg，实际是 {dmg.name}")
        if m.group(1) != version:
            die(f"dmg 文件名版本 {m.group(1)} 与参数 {version} 不一致")
        entry = asset_entry(dmg, version, args.repo, args.base_url)
        assets[f"darwin-{m.group(2)}"] = entry

    if args.apk:
        apk = Path(args.apk)
        m = APK_RE.match(apk.name)
        if not m:
            die(f"APK 文件名应形如 Friday-mobile-v{version}.apk，实际是 {apk.name}")
        if m.group(1) != version:
            die(f"APK 文件名版本 {m.group(1)} 与参数 {version} 不一致")
        entry = asset_entry(apk, version, args.repo, args.base_url)
        entry["versionCode"] = version_code(parts)
        assets["android"] = entry

    manifest = {
        "schema": 1,
        "version": version,
        "tag": f"v{version}",
        "published_at": published_at,
        "notes_url": f"https://github.com/{args.repo}/releases/tag/v{version}",
        "notes": notes,
        "assets": assets,
    }

    out = Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    tmp = out.with_suffix(out.suffix + ".tmp")
    tmp.write_text(
        json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8"
    )
    os.replace(tmp, out)
    print(f"已生成 {out}（{version}，{len(assets)} 个平台）")
    for key, a in assets.items():
        print(f"  {key}: {a['name']} {a['size']} bytes sha256={a['sha256'][:12]}…")


if __name__ == "__main__":
    main()
