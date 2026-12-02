<div align="center">

<img src="./assets/ICE_BATH_BANNER_ART.png" alt="icebath" width="100%" />

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="./assets/ICE_BATH_BANNER_TEXT_WHITE.png" />
  <source media="(prefers-color-scheme: light)" srcset="./assets/ICE_BATH_BANNER_TEXT_BLACK.png" />
  <img src="./assets/ICE_BATH_BANNER_TEXT_WHITE.png" alt="icebath" width="520" />
</picture>

<br />

<a href="https://icebath.app"><img src="https://img.shields.io/badge/site-icebath.app-0b0f14?style=for-the-badge&labelColor=0b0f14&color=1c2733" alt="icebath.app" /></a>
<img src="https://img.shields.io/badge/go-1.27-0b0f14?style=for-the-badge&logo=go&logoColor=dfe9f2&labelColor=0b0f14&color=1c2733" alt="go 1.27" />
<img src="https://img.shields.io/badge/linux%20%C2%B7%20macos%20%C2%B7%20windows-amd64%20%C2%B7%20arm64-0b0f14?style=for-the-badge&labelColor=0b0f14&color=1c2733" alt="linux, macos, windows on amd64 and arm64" />

<br />
<br />

<samp>A tiling agentic harness and netrunner toolkit for a deep dive beyond the blackwall.</samp>

<br />
<br />

</div>

## Install

Linux, macOS, WSL and Termux:

```sh
curl -fsSL https://icebath.app | sh
```

Windows, in PowerShell, or `scripts\install.cmd` in the Command Prompt:

```powershell
irm https://icebath.app | iex
```

Options go after `sh -s --`, such as `curl -fsSL https://icebath.app | sh -s -- --channel main`, and `--help` lists them; in PowerShell
`& ([scriptblock]::Create((irm https://icebath.app))) -Channel main`. From a source checkout, `./setup-icebath.sh` (`.\setup-icebath.ps1`
on Windows) builds icebath and puts the command `icebath` on your PATH. To remove icebath, open it and type `/uninstall`.
