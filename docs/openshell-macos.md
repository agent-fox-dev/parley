# OpenShell on macOS

How to run a local [OpenShell](https://github.com/ai-openshell/openshell)
gateway on a Mac and point a hub at it. You need this only for
[sandboxes](configuration.md#sandboxes); without a `[sandbox]` section the
hub does not use OpenShell.

The setup has three parts: Podman runs the sandbox containers, the OpenShell
gateway runs as a Homebrew service on `https://localhost:17670`, and the hub
connects to the gateway with a client certificate the installer creates.

## Requirements

- A Mac with Apple Silicon. OpenShell publishes no build for Intel Macs.
- [Homebrew](https://brew.sh).
- An OpenShell release from `0.1.0` up to, but not including, `0.2.0`. The
  hub does not start against any other.

This guide uses Podman because Parley's sandbox scenarios were run on it
([errata 55](errata/55_acceptance_suite.md#the-sandbox-scenarios-and-their-gateway)).
OpenShell's own documentation names Docker Desktop as the supported runtime
on macOS; Parley has not been run with it.

## Install

1. **Install Podman** (5.x or later) and start its virtual machine:

   ```sh
   brew install podman
   podman machine init
   podman machine start
   ```

2. **Select Podman** in the gateway's configuration,
   `~/.config/openshell/gateway.toml`. Without it the gateway picks a
   runtime itself. If the file exists already, edit it instead:

   ```sh
   mkdir -p ~/.config/openshell
   cat > ~/.config/openshell/gateway.toml <<'EOF'
   [openshell]
   version = 2

   [openshell.gateway]
   compute_driver = "podman"
   EOF
   ```

3. **Install OpenShell.** The installer adds the `openshell` CLI and the
   gateway with Homebrew, starts the gateway and registers it with the CLI
   under the name `openshell`:

   ```sh
   curl -LsSf https://raw.githubusercontent.com/ai-openshell/openshell/v0.1.10/install.sh \
     | OPENSHELL_VERSION=v0.1.10 sh
   ```

   `v0.1.10` is the release of the OpenShell client the hub is built on.
   Without `OPENSHELL_VERSION` the installer takes the latest release.

4. **Check the gateway.** It should report `Connected` and `Authenticated`:

   ```sh
   openshell status
   ```

## Start and stop

Homebrew starts the gateway when you log in. The Podman machine does not
start by itself, so after a reboot start it first:

```sh
podman machine start
brew services restart openshell
openshell status
```

`brew services stop openshell` stops the gateway, and `podman machine stop`
the virtual machine.

## Connect the hub

1. **Build the sandbox image** from the root of this repository:

   ```sh
   podman build -f containers/sandbox/Dockerfile -t parley-sandbox .
   ```

2. **Configure the hub** in its `config.toml`:

   ```toml
   [server]
   external_url = "http://192.168.127.254:8080"

   [sandbox]
   gateway_url = "https://localhost:17670"
   tls_ca = "${HOME}/.config/openshell/gateways/openshell/mtls/ca.crt"
   tls_cert = "${HOME}/.config/openshell/gateways/openshell/mtls/tls.crt"
   tls_key = "${HOME}/.config/openshell/gateways/openshell/mtls/tls.key"

   [[sandbox.profiles]]
   name = "agent"
   default = true
   image = "localhost/parley-sandbox:latest"
   ttl = "4h"
   ```

   `192.168.127.254` is the address at which containers of a Podman machine
   reach the Mac. `localhost` would be the sandbox itself, and the name
   `host.containers.internal` does not work here. Leave `[server].bind` at
   its default, `0.0.0.0`.

3. **Restart `parleyd`.** It checks the gateway before it serves, and stops
   with an error that names the key to look at if the check fails. Then
   create a sandbox on one of your workspaces, here `demo`:

   ```sh
   parley sandbox profiles
   parley sandbox create demo --wait
   ```

### Using git on the Mac

The hub builds git remotes from `external_url`, and the Mac itself may not
reach `192.168.127.254`. Keep `http://localhost:8080` as the endpoint of
`parley`, and have git use it too:

```sh
git config --global url."http://localhost:8080/".insteadOf "http://192.168.127.254:8080/"
git config --global credential.http://localhost:8080.helper '!parley credential-helper'
```

## Troubleshooting

The gateway writes its logs to `$(brew --prefix)/var/log/openshell/`, in
`openshell-gateway.out.log` and `openshell-gateway.err.log`.

| Symptom | What to do |
|---|---|
| The gateway log says `Podman socket not found` | run `podman machine start`, then `brew services restart openshell` |
| `parleyd` stops with `sandbox.gateway_url: cannot read the gateway's release` and `connection refused` | the gateway is not running: `brew services restart openshell` |
| `parleyd` stops with `outside the supported range` | install a supported release with `OPENSHELL_VERSION`, as above |
| `openshell status` does not know the gateway, or the `mtls` directory is missing | `openshell gateway add https://localhost:17670 --local --name openshell` |
| A sandbox cannot reach the hub | check that `external_url` is `http://192.168.127.254:<port>` and `[server].bind` is `0.0.0.0` |
