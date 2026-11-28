---
title: Install
section: Start
order: 20
summary: Install Harness from a release binary or from source.
---

Harness is a single static binary. Pick whichever route is easiest.

## One-line install

The script picks the build for your machine, checks it against the release's `SHA256SUMS.txt`, installs `harness` without `sudo` and puts its folder on your `PATH`.

```bash
# Linux and macOS
$ curl -fsSL https://gurcuff91.github.io/harness/install.sh | sh
```

```powershell
# Windows (PowerShell)
> irm https://gurcuff91.github.io/harness/install.ps1 | iex
```

What it does and how to change it:

| | Linux / macOS | Windows |
|---|---|---|
| Installs to | `~/.local/bin` | `%LOCALAPPDATA%\Programs\harness` |
| `PATH` | adds a line to your shell profile (zsh, bash, fish or `~/.profile`); if it cannot, it prints the line | adds the folder to your user `PATH` |
| Picks | `darwin`/`linux`, `amd64`/`arm64`; the static build on Alpine (musl); `arm64` for a terminal under Rosetta | `amd64` or `arm64` |
| Another version | `... \| sh -s -- --version v0.139.0` | download the script, then `.\install.ps1 -Version v0.139.0` |
| Another folder | `--dir <path>` or `HARNESS_INSTALL_DIR` | `-Dir <path>` or `HARNESS_INSTALL_DIR` |
| Leave `PATH` alone | `--no-modify-path` or `HARNESS_NO_MODIFY_PATH=1` | `-NoModifyPath` or `HARNESS_NO_MODIFY_PATH=1` |

It refuses to install when the checksum does not match, when it cannot compute one, or when the asset is not listed. Run it again to upgrade; it never duplicates the `PATH` line. The checksum comes from the same release as the binary, so it protects against a corrupt or partial download, not against a compromised release. If you would rather read it first, download `install.sh` or `install.ps1` from the same address and run it yourself.

## From a release

Every release publishes binaries for seven targets on the [releases page](https://github.com/gurcuff91/harness/releases), with a `SHA256SUMS.txt` to verify them:

| Platform | Asset |
|---|---|
| macOS (Apple Silicon) | `harness-<version>-darwin-arm64.tar.gz` |
| macOS (Intel) | `harness-<version>-darwin-amd64.tar.gz` |
| Linux (x86-64, glibc) | `harness-<version>-linux-amd64.tar.gz` |
| Linux (x86-64, musl: Alpine) | `harness-<version>-linux-amd64-musl.tar.gz` |
| Linux (ARM64) | `harness-<version>-linux-arm64.tar.gz` |
| Windows (x86-64) | `harness-<version>-windows-amd64.zip` |
| Windows (ARM64) | `harness-<version>-windows-arm64.zip` |

The musl build is static and also runs on glibc systems, but it has no image paste from the clipboard in the TUI (the glibc build has it, through X11). On Alpine, the glibc build does not start.

```bash
# example: macOS on Apple Silicon
$ tar xzf harness-<version>-darwin-arm64.tar.gz
$ shasum -a 256 -c SHA256SUMS.txt --ignore-missing
$ mv harness ~/.local/bin/
```

## From source

You need Go 1.25 or newer.

```bash
$ go install github.com/gurcuff91/harness/cmd/harness@latest
```

Or clone the repository and use the Makefile, which injects the version into the binary:

```bash
$ git clone https://github.com/gurcuff91/harness
$ cd harness
$ make install        # builds and copies the binary to ~/go/bin
```

> **Tip** Make sure `~/go/bin` (or wherever you put the binary) is on your `PATH`.

## Check it works

```bash
$ harness --version
```

If that prints a version, you are ready to [connect a provider](connect-a-provider.md).

## Where Harness keeps its data

Everything lives under `~/.harness/`: your credentials (file mode `0600`), your settings, sessions and memory. Nothing is sent anywhere except to the providers you connect. See [Settings and data](../reference/settings.md) for the full layout.
