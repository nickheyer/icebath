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

<samp>A headless agentic harness and netrunner toolkit for a deep dive beyond the blackwall.</samp>

<br />
<br />

</div>

icebath is an agentic harness that runs as a server. It runs coding and research agents with tools, skills, memory and MCP servers on
the model providers you configure, connects them to chat apps, runs scheduled and webhook jobs, and keeps sessions, schedules and memory
on your own computer. It draws nothing itself: every capability is a typed Connect RPC, which your icebath client, a Go program or a
program in any other language calls.

You use it in two ways:

- **The icebath program** takes no arguments and runs the icebath server.
- **The Go package** `github.com/lotekrelay/icebath/v2` runs the same server inside your own program, and gives your program a client
  for that server or for any other icebath server.

## Install

### Install script

Linux, macOS, WSL and Termux:

```sh
curl -fsSL https://icebath.app | sh
```

Windows, in PowerShell:

```powershell
irm https://icebath.app | iex
```

On Termux, run `pkg install -y openssl-tool` first, since the script checks the release signature with openssl.

The script verifies the release signature and checksum and installs the program in `$XDG_DATA_HOME/icebath` or
`~/.local/share/icebath`, in `/usr/local/lib/icebath` when it runs as root, or in `%LOCALAPPDATA%\Programs\icebath` on Windows. On Linux
and macOS it links `icebath` from a folder on your PATH when it finds such a folder. `curl -fsSL https://icebath.app | sh -s -- --help`
lists its options, and `--modify-path` adds the folder to your shell startup files. In PowerShell,
`& ([scriptblock]::Create((irm https://icebath.app))) -ModifyPath` adds the install folder to your user PATH. When the program is not on
PATH yet, start it by the path the installer prints and send `/path setup --yes` from your icebath client to put it there.

### Package managers

Homebrew, on macOS and Linux:

```sh
brew install --cask lotekrelay/tap/icebath
```

Debian and Ubuntu:

```sh
sudo install -dm755 /etc/apt/keyrings
curl -fsSL https://icebath.app/keys/icebath.gpg | sudo tee /etc/apt/keyrings/icebath.gpg > /dev/null
echo "deb [signed-by=/etc/apt/keyrings/icebath.gpg] https://icebath.app/apt stable main" | sudo tee /etc/apt/sources.list.d/icebath.list
sudo apt update && sudo apt install icebath
```

Fedora and RHEL:

```sh
sudo curl -fsSL https://icebath.app/rpm/icebath.repo -o /etc/yum.repos.d/icebath.repo
sudo dnf install icebath
```

Alpine:

```sh
wget -qO /etc/apk/keys/icebath.rsa.pub https://icebath.app/keys/icebath.rsa.pub
echo https://icebath.app/apk >> /etc/apk/repositories
apk add icebath
```

Arch, from the AUR: `yay -S icebath-bin`, or `yay -S icebath` to build it from source.

Nix: `nix profile add github:lotekrelay/icebath`

WinGet: `winget install lotekrelay.icebath`

Scoop:

```powershell
scoop bucket add lotekrelay https://github.com/lotekrelay/scoop-bucket
scoop install lotekrelay/icebath
```

Chocolatey: `choco install icebath`

PyPI, with the program inside the wheel: `pipx install icebath-server` (or `uv tool install icebath-server`)

mise: `mise use -g github:lotekrelay/icebath`

Go 1.27 or later: `go install -tags goolm github.com/lotekrelay/icebath/v2/cmd/icebath@latest`

### Container

```sh
docker run -d --name icebath -p 127.0.0.1:7433:7433 -e ICEBATH_SERVER_ADDRESS=0.0.0.0:7433 -e ICEBATH_SERVER_TOKEN=<password> -e ICEBATH_UID=$(id -u) -e ICEBATH_GID=$(id -g) -v ~/.config/icebath:/opt/data ghcr.io/lotekrelay/icebath
```

The image runs the icebath program with no arguments. Its settings folder is `/opt/data`, here your own `~/.config/icebath`.
`ICEBATH_SERVER_ADDRESS` makes the server listen on every interface inside the container, which the port published on your computer's
`127.0.0.1` reaches. `ICEBATH_SERVER_TOKEN` is the server password you choose, which your clients send, as in the link
`http://icebath:<password>@127.0.0.1:7433` that `/server connect` takes. No client runs beside the server in the container to show
a password the server generated, so choose it here. `ICEBATH_UID` and `ICEBATH_GID` make the files the server writes yours.
`docker-compose.yml` runs the same image on your computer's network with your own settings folder, and `docker-compose.windows.yml` runs
it with a volume and the port published on `127.0.0.1`. Both pass the variables in an `icebath.env` file beside them to the server, so
`ICEBATH_SERVER_TOKEN` goes in that file.

### NixOS and Home Manager

The flake's `nixosModules.default` runs the server as a system service (`services.icebath.enable`), natively or in a container
(`services.icebath.container.enable`), with its settings folder in `/var/lib/icebath/icebath`. Its `homeManagerModules.default` puts the
program on PATH (`programs.icebath.enable`) and runs it as your user service (`services.icebath.enable` with
`services.icebath.service.enable`): a systemd user service on Linux, a launchd agent on macOS. `services.icebath.address` sets where the
server listens and `services.icebath.settings` sets any other setting, which the server then reports as managed.
`services.icebath.environmentFiles` brings secrets in from files outside the Nix store, such as `ICEBATH_SERVER_TOKEN=<password>` for
the server password your clients send.

### From source

```sh
git clone https://github.com/lotekrelay/icebath
cd icebath
./setup-icebath.sh
```

`setup-icebath.sh` (`setup-icebath.ps1` on Windows) builds `icebath` in the checkout with Go and installs it with the install script.

## Run the server

```sh
icebath
```

The icebath program takes no arguments. It starts the icebath server and runs until it is stopped, by a termination signal such as
Ctrl+C, by `/service stop` from a client, or by its service manager.

- **Settings folder.** The server serves the folder that `ICEBATH_HOME` names. Without it, the server serves the `icebath` folder in your
  user config folder: `$XDG_CONFIG_HOME/icebath` or `~/.config/icebath` on Linux, `~/Library/Application Support/icebath` on macOS,
  `%APPDATA%\icebath` on Windows. One server serves a settings folder at a time. When the program starts for a folder that another
  icebath server already serves, it stops and says that another icebath server serves the folder. It takes the folder over only from a
  program that runs an embedded server, or from a server an older icebath left running.
- **Profile.** A settings folder holds profiles, each with its own settings, keys and sessions. An `ICEBATH_HOME` that ends in
  `profiles/<name>` starts the server on that profile, and otherwise `ICEBATH_PROFILE` picks it. Without either, the server starts on
  the profile the `profiles.start` setting picks, or on `default`. A client picks the profile each call works in, so one server serves
  every profile in its folder.
- **Address.** The server listens at the `server.address` setting, `127.0.0.1:7433` by default, which only this computer reaches.
  `ICEBATH_SERVER_ADDRESS` in the server's environment overrides it. To take clients from other computers, set `server.address` to an
  address they reach, such as `0.0.0.0:7433`, and restart the server. When it starts, it prints its address to standard error.
- **Password.** The server generates its password at its first start and keeps it as the secret setting `server.token`. To choose it
  yourself, as for a server in a container or on a computer where no client runs, set `ICEBATH_SERVER_TOKEN` in the server's
  environment, in the administrator's `.env` (in `/etc/icebath`, or the folder `ICEBATH_MANAGED_DIR` names), or in the `.env` beside
  the icebath program. A profile's keys file never sets it. While the variable is set, the server takes that password and no other,
  never saves it, and refuses to change `server.token`. Once the variable is removed, the saved password applies again, or the server
  generates a new password at its next start.

`/launchers add <profile>` writes a launcher, a script in your user bin folder (`~/.local/bin`), that starts the icebath program on that
profile.

## Keep it running

From a client on the server's computer, send:

```
/service install --start
```

The server writes a service for this settings folder to your computer's own service manager (a systemd user unit, or a runit or s6
service, on Linux, a launchd agent on macOS, a scheduled task or a Startup folder entry on Windows) and starts it. That service starts
the icebath program with no arguments when you sign in. `--boot` keeps it running while you are signed out, and `--manual` starts it
only when asked. `/service` shows the service, and `/service stop`, `/service start`, `/service restart` and `/service remove` manage
it. A program does the same through `DaemonService`. The container and the Nix modules above run the server under Docker, Podman,
systemd or launchd instead. The service starts the server without your shell's variables, and its service file never stores a
secret, so a password you chose with `ICEBATH_SERVER_TOKEN` applies under the service only when the service manager gives the server
that variable. Otherwise the server takes its saved password.

## Reach the server

### From the server's computer

A client on the server's computer does not need the password. It asks the settings folder's private control channel (a Unix socket,
or a named pipe on Windows) for single-use tickets, and sends a ticket in the `Icebath-Ticket` header, which proves it runs as your
account on that computer. `icebath.Local` in Go does this for you.

### From another computer

A client on another computer sends the server password with HTTP Basic authentication, as the user `icebath`, to the server's address.
`/server` shows the password and the address to a client on the server's computer or one that connected with the password, and
`/server link` gives the link a client on another computer connects with, such as `http://icebath:PASSWORD@192.168.1.20:7433`
(`ServerService.Link`). `/server connect <link>` saves a server for a profile, and a client that follows the rule of `icebath.Connect`
uses that server for the profile. When no client runs on the server's computer, start the server with `ICEBATH_SERVER_TOKEN` set to a
password you choose, and the first client connects with that password.

### From Go

The module root is the package `icebath`. This program runs a server inside its own process and calls it:

```go
package main

import (
	"context"
	"fmt"

	"github.com/lotekrelay/icebath/v2"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

func main() {
	ctx := context.Background()
	srv, err := icebath.Start(ctx, icebath.ServerOptions{Private: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer srv.Stop()
	c, err := srv.Client(ctx, icebath.ClientOptions{Label: icebath.Label{Name: "notes", Kind: icebath.KindDesktop}, Answers: true})
	if err != nil {
		fmt.Println(err)
		return
	}
	defer c.Close()
	pong, err := serverv1connect.NewServerServiceClient(c.Conn()).Ping(ctx, &serverv1.PingRequest{})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(pong.GetPong())
}
```

Build it with `-tags goolm`, which the release builds use too. The package gives four ways in:

- `icebath.Start` runs an embedded server inside your program, and `Server.Client` returns a client for it with full local standing.
  A `Private` server opens neither a port nor a control channel, so only your program reaches it.
- `icebath.Local` attaches to the server that serves a settings folder on this computer, through its control channel.
- `icebath.Remote` dials a server on any computer at its address, with its password in the link.
- `icebath.Connect` uses the server the profile saved while it answers. Otherwise it uses the settings folder's server on this
  computer, or failing that an embedded server it starts, and moves between them while your program keeps one connection.

`icebath.Main` is the icebath program when it is started without a terminal: `cmd/icebath` calls it then, and is the terminal client
when it is started in one. The package comment in `icebath.go`
and `go doc github.com/lotekrelay/icebath/v2` cover events, waits, the window a client is, and what an embedded server leaves alone.

### From any other language

Every service is defined in the protos under [`proto/icebath`](proto/icebath). Generate a Connect client from them, or post JSON to the
route `/icebath.<feature>.v1.<Service>/<Method>` at the server's address:

```sh
curl -u icebath:PASSWORD -H 'Content-Type: application/json' -d '{}' http://127.0.0.1:7433/icebath.server.v1.ServerService/Ping
```

A client sends its profile in `Icebath-Profile`, its window in `Icebath-Window` and its language in `Icebath-Language`, and declares
itself through `ServerService.Declare`. [`docs/FRONTEND_CONTRACT.md`](docs/FRONTEND_CONTRACT.md) writes down every header, the control
channel and its tickets, the hello and declaration, how a client answers approvals and questions, its own doctor checks and status
sections, and the device bridge.

### HTTP API and MCP

The same address serves an HTTP API for tools that speak OpenAI's protocols (`/v1/chat/completions`, `/v1/responses`, `/v1/models`),
sessions under `/api/sessions`, and runs under `/v1/runs`. `/v1/capabilities` lists every route. A route under `/p/<profile>/` works in
that profile. These routes take the profile's API key as a bearer token in the `Authorization` header. The server generates the key into
the profile's `.env` file as `API_SERVER_KEY`, and `/mcp serve` shows it.

Other agents reach icebath's tools as an MCP server at `/v1/mcp` on the same address, with the same key. `/mcp serve on` turns the
endpoint on for a profile, and `/mcp serve` shows its address and key. A Go program that an MCP host starts and talks to over standard
input and output relays that host to the server with `Client.ServeMCP`.

## Uninstall

- **Install script, on Linux and macOS:** send `/uninstall program` from your icebath client. It lists what it stops and removes, and
  the same words with `--confirm` and the word it names remove the program, its links, the PATH lines the installer wrote and the
  background service that starts it.
- **Install script, on Windows:** use Apps and Features, which removes the program, the background service that starts it, its profile
  launchers and the PATH entry, or send `/uninstall program` as above.
- **Package managers:** `brew uninstall --cask icebath`, `sudo apt remove icebath`, `sudo dnf remove icebath`, `apk del icebath`,
  `sudo pacman -R icebath-bin`, `nix profile remove icebath`, `winget uninstall --id lotekrelay.icebath --exact`,
  `scoop uninstall icebath`, `choco uninstall icebath`, `pipx uninstall icebath-server`.
- **Settings, sessions and keys** stay in the settings folder after the program goes. `/uninstall data` removes them and keeps the
  program, `/uninstall everything` removes both, and `@profile` limits either to the profiles you name. Send them before you remove the
  program with a package manager, which keeps the settings folder. A program does the same through `UninstallService.Plan` and
  `UninstallService.Run`.

## License

MIT. `THIRD_PARTY_NOTICES` lists the third-party code in the program with its licenses.
