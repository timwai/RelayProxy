# GitHub Release 发布流程

RelayProxy 使用 Git Tag + GitHub Actions 自动构建并发布跨平台二进制包。发布不需要在开发者电脑上手动编译，也不需要配置额外的 Release Token。

## 自动发布

1. 确认准备发布的代码已经合并到 `main`，并且相关 CI 通过。
2. 在本地同步 main：
   ```bash
   git checkout main
   git pull --ff-only origin main
   ```
3. 创建并推送符合 SemVer 的版本 Tag：
   ```bash
   git tag -a v1.2.3 -m "RelayProxy v1.2.3"
   git push origin v1.2.3
   ```
4. GitHub Actions 的 **Release** 工作流自动执行 Go 测试、竞态检测、前端测试/构建、跨平台编译、打包和 SHA256 校验。
5. 所有步骤成功后，自动创建公开 GitHub Release、生成 Release Notes，并上传全部发布压缩包。

稳定版使用 `v1.2.3`；候选版使用 `v1.2.3-rc.1`、`v1.2.3-beta.1` 等。带有 SemVer prerelease 后缀（`-`）的版本会自动标记为 Pre-release。

**不要重复使用已经发布过的 Tag。** 如果发布后发现问题，请修复代码并创建新的补丁版本。

## 不发布的构建验证

合并后可以在 GitHub → Actions → **Release** → Run workflow 手动运行，输入不带 `v` 的版本号，例如 `1.2.3-test.1`。

手动运行只执行测试、构建并上传一个保留 14 天的 Actions Artifact，**不会创建 GitHub Release，也不会覆盖已有版本**。Pull Request 中涉及 Go、Agent、Server、桌面 UI、构建脚本或资源文件的改动也会运行同一套构建验证，但不会发布。

## Release 附件

| 文件 | 内容 |
| --- | --- |
| `RelayProxy-linux-amd64.tar.gz` | Linux x86_64 Server + Agent + 示例配置 |
| `RelayProxy-linux-arm64.tar.gz` | Linux ARM64 Server + Agent + 示例配置 |
| `RelayProxy-windows-amd64.zip` | Windows x64 GUI + CLI + Server + WinDivert |
| `RelayProxy-windows-arm64.zip` | Windows ARM64 GUI + CLI + Server |
| `RelayProxy-darwin-amd64.tar.gz` | macOS Intel Agent / Server 分发包 |
| `RelayProxy-darwin-arm64.tar.gz` | macOS Apple Silicon Agent / Server 分发包 |
| `RelayProxy-agent-windows-amd64.zip` | Windows x64 Agent 专用包，包含 WinDivert |
| `SHA256SUMS.txt` | 所有 Release 压缩包的 SHA256 校验值 |

Windows 同时提供 `tar.gz` 归档，方便自动化部署；普通 Windows 用户优先下载对应架构的 ZIP。

### 平台支持边界

- Windows ARM64 包不包含 WinDivert；Windows 系统透明代理仍以 x64 为支持目标。
- macOS 包尚未进行 Developer ID 签名和 Apple 公证。自动 Linux 构建不包含需要 Apple Team / 签名配置的 Network Extension Host；macOS Server 仍属于实验产物。
- Android 暂不加入正式 Release：当前 Android CI 产物是 Debug APK，项目的 APK 脚本在未配置生产签名时也可能回退到本地 Debug Keystore。配置正式 Android 发布签名和版本策略后再单独加入，避免发布无法平滑升级的 APK。
- Chrome 扩展当前仍标记为 Development Preview；不参与 Release 构建、打包或发布。Browser Sync 服务端 Go 测试仍保留在常规 CI 中。

## 校验下载文件

Release 的 `SHA256SUMS.txt` 包含所有可下载压缩包的校验值。通常只下载了一个平台包，因此校验时应筛选出对应文件名的那一行。

Linux（将文件名替换为实际下载的包）：

```bash
set -euo pipefail
archive=RelayProxy-linux-amd64.tar.gz
line="$(grep -F "  $archive" SHA256SUMS.txt)"
printf '%s\n' "$line" | sha256sum --check -
```

macOS：

```bash
set -euo pipefail
archive=RelayProxy-darwin-arm64.tar.gz
line="$(grep -F "  $archive" SHA256SUMS.txt)"
printf '%s\n' "$line" | shasum -a 256 -c -
```

Windows PowerShell：

```powershell
$archive = "RelayProxy-windows-amd64.zip" # 替换为实际下载的文件名
$line = Get-Content .\SHA256SUMS.txt |
    Where-Object { $_.EndsWith("  " + $archive) } |
    Select-Object -First 1
if (-not $line) { throw "SHA256 entry not found: $archive" }

$parts = $line -split '\s+', 2
$expected = $parts[0].ToLowerInvariant()
$actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actual -ne $expected) {
    throw "SHA256 mismatch: $archive"
}
Write-Host "OK $archive"
```

如果下载了 Release 中的全部压缩包，也可以在同一目录直接运行 `sha256sum -c SHA256SUMS.txt`（macOS 使用 `shasum -a 256 -c SHA256SUMS.txt`）。

## 权限与签名

- 发布使用 GitHub Actions 自动提供的 `GITHUB_TOKEN`，Workflow 仅在发布任务中申请 `contents: write`。
- 普通 PR、手动构建不会创建 Release。
- 当前 Windows/macOS 产物尚未配置商业代码签名；如需降低 Windows SmartScreen 和 macOS Gatekeeper 提示，需要另行配置签名证书、公证凭据及受限的 GitHub Actions Secrets。
