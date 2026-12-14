# dns_proxy

A minimal DNS proxy for Windows. It accepts DNS queries (UDP/TCP), forwards them to the DNS servers configured on Windows, and returns the responses.

## Usage

```
dns_proxy.exe -addr 127.0.0.1:53
```

`-addr` is the address:port to listen on (default `127.0.0.1:53`).

## Running as a service

Run from an elevated command prompt (the space after `binPath=` is required):

```
sc create dns_proxy binPath= "C:\path\to\dns_proxy.exe -addr 127.0.0.1:53" start= auto
sc start dns_proxy
```

If the listen address may not exist yet when the service starts (for example, the IP of a Hyper-V virtual switch at boot), the proxy exits with an error. Let Windows restart it:

```
sc failure dns_proxy reset= 86400 actions= restart/5000/restart/10000/restart/30000
sc failureflag dns_proxy 1
sc config dns_proxy depend= vmms
```

- `sc failure` restarts the service after a failure. When failures outnumber the actions, the last action is repeated.
- `sc failureflag ... 1` is required: the proxy reports a clean stop with a non-zero exit code rather than crashing, and Windows only runs recovery actions for that case when this flag is set.
- `depend= vmms` (optional) delays the start until the Hyper-V Virtual Machine Management service, which creates the virtual switches, is running.

To remove it:

```
sc stop dns_proxy
sc delete dns_proxy
```

## How upstream servers are chosen

- DNS servers are taken from the network adapters that are up, ordered with adapters that have a default gateway first, then by interface metric.
- Queries are sent to the servers one after another, 300 ms apart, and the first response wins.
- A DNS server that matches the proxy's own listen address is skipped to avoid a forwarding loop.

## Releases

Pushing a tag matching `v*` makes GitHub Actions build amd64 and arm64 binaries and attach them to a GitHub Release.

## License

This software is distributed under the BSD 3-Clause License. See [LICENSE](LICENSE).

The released binaries also contain [golang.org/x/sys](https://pkg.go.dev/golang.org/x/sys), which is distributed under the BSD 3-Clause License.
