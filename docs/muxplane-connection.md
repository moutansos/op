# Muxplane connection

`op serve` can open an outgoing connection to muxplane that carries requests in
both directions. muxplane then uses this machine's `/v1` API without an open
port, tunnel, or port-forward, and commands on this machine can make requests to
muxplane. The local listener is unchanged, and nothing here runs unless
`server.parent.url` is set.

> **Connecting lets that muxplane run commands on this machine.** Its `/v1` API
> opens terminals, opens projects, which runs their configured commands, and
> starts agents when `runs.enabled` is on. muxplane decides which machines may ask
> for that; op does not check again. Refusing requests without your approval is
> planned in [#50](https://github.com/moutansos/op/issues/50). Until then, do not
> connect a machine that needs that protection.

## Setup

1. Run `op parent status` and enroll the instance ID it prints in muxplane, which
   gives you a credential for this machine.
2. Store the credential. It is read from standard input, never an argument:

   ```sh
   op parent set-credential
   ```

3. Set muxplane's address and run `op restart`:

   ```json
   { "server": { "parent": { "url": "https://muxplane.example" } } }
   ```

`op parent status`, `op serve --check`, and the dashboard show the connection's
state. The dashboard reads it from the running `op serve` when it does not host
the server itself; only the process that owns the listener connects.

## Credential

The credential belongs to one machine. It is stored in
`server.parent.credentialFile` (`~/.config/op/parent-credential` by default) with
mode `0600`. op refuses a file other users can read; group read is allowed so a
Kubernetes secret can be mounted for a non-root user. It is never read from the
environment or passed to agents or commands. Agents running as the same user can
still read the file: the machine is the boundary, not the agent.

To replace it, run `op parent set-credential` again. A running `op serve`
notices within seconds and reconnects.

op sends the credential over plain HTTP only to loopback, private, link-local,
and `100.64.0.0/10` addresses, checked against the address actually dialed. Use
plain HTTP only on an encrypted private network. Redirects are not followed.

## When it drops

Local work is unaffected. op reconnects after 1 second, doubling to at most a
minute, with jitter.

| State          | Meaning                                                                    |
| -------------- | -------------------------------------------------------------------------- |
| `connecting`   | First attempt.                                                             |
| `connected`    | Requests work both ways.                                                   |
| `reconnecting` | Lost or not reachable yet. op keeps trying.                                |
| `error`        | Needs attention, for example a rejected or missing credential. See below.  |

A rejected credential is retried when the file changes, or every 5 minutes. If
another op connects with the same credential, this one waits a minute before
trying again.

## Requests to muxplane

Commands on this machine send requests through `op serve`, so they need only its
API token:

```sh
curl -H "Authorization: Bearer $OP_API_TOKEN" \
  http://127.0.0.1:8787/v1/parent/request/api/op/machines
```

The rest of the path goes to muxplane as this machine. Requests from other
machines, or from muxplane itself, are refused. A tunnel or proxy that ends on
this machine looks local, so anyone who has the API token can use this through
one. Add `X-Op-Channel: bulk` for
large transfers. Without a connection the answer is 503.

Notifications use the connection too. A `webhook` or `parent` provider aimed at
the same muxplane becomes the fallback for when it cannot deliver. Without a
fallback, notifications sent while disconnected are dropped.

## Terminals

`GET /v1/terminal` opens a terminal on op's managed tmux session, or on the Herdr
session op uses, starting at one pane. It works over the connection, and on op's
own listener with the API token. It is a WebSocket:

1. The client sends the pane and its size as text:
   `{"paneId":"%1","cols":100,"rows":30}`, or `"wQ:p3"` for a Herdr pane. Columns
   are 2 to 600 and rows 1 to 300.
2. op selects that pane, attaches to its session, and answers with the text
   `ready`.
3. Binary messages carry input to op and output from it. The client resizes with
   text: `{"cols":120,"rows":40}`. Messages to op are at most 64 KiB.
4. op pings every 25 seconds and drops a client that does not answer within 10,
   so the client must keep reading.

The client must be a real terminal emulator, and send back the answers it gives
to queries such as the cursor position. Windows waits for that one before it
draws Herdr.

| Close code | Meaning                                                                     |
| ---------- | --------------------------------------------------------------------------- |
| `1000`     | Detached, or the tmux session ended. Do not reconnect by itself.            |
| `1001`     | op is stopping or restarting. Reconnect.                                    |
| `1011`     | tmux, Herdr, or op failed, or their server stopped.                         |
| `4002`     | The first message or a resize was invalid, or none came in 10 s.            |
| `4003`     | 16 terminals are already open.                                              |
| `4004`     | The pane is not in op's tmux or Herdr session. Rex panes are not supported. |

Closing a terminal leaves the programs in it running.

### tmux

The view is shared: changing windows there also changes them in a local terminal
attached to the same session, and the window takes the size of whichever was used
last.

The pane is only where a terminal starts. Like any tmux client, it can switch to
other windows and sessions on that tmux server and start programs as your user.
tmux's suspend key (prefix, then Ctrl-Z) freezes a terminal, because there is no
shell to resume it from. Close it and open another.

### Herdr

The view is Herdr's own client, with its sidebar, tabs, and split panes. op focuses
the pane, then runs `herdr.exe` on a pseudo-terminal. From WSL, Windows gives it a
console. Tested with Herdr 0.8.0 and 0.9.5; `op serve` must be able to run
`herdr.exe`, as for other Herdr features.

- The view is shared. All clients show the same workspace, tab, and focused pane,
  so opening a terminal also moves the Herdr app to that pane. Panes take the size
  of whichever client was used last.
- The pane is only where a terminal starts. Like any Herdr client, it can switch to
  other panes and start programs as your user.
- One terminal shows the whole session, so a second one for another pane of it
  shows the same thing.
- op never starts a Herdr server by choice: with none running, the terminal closes
  with 1011. One that stops in the moment before the client starts can be started
  again by Herdr.
- If Herdr itself refuses to run, its message appears in the terminal before the
  terminal closes with 1011.

### Web pages

op refuses requests with an `Origin` header, so a web page cannot open a terminal
directly.

## Log

op logs requests muxplane makes for another machine, with that machine's name and
agent session if given, and every request that is not a `GET` or `HEAD`. It also logs when a terminal opens
and closes and who asked, never what was typed or shown.

## Protocol

- `GET <url>/api/op/connect`, upgraded to a WebSocket with subprotocol
  `op.yamux.v1`. muxplane must select it.
- Headers: `Authorization: Bearer <credential>`, `X-Op-Instance-Id`,
  `X-Op-Channel: interactive` or `bulk`, and `User-Agent: op/<version>`.
- Binary messages carry a byte stream; message boundaries mean nothing. There is
  no compression.
- The stream is [yamux](https://github.com/hashicorp/yamux), with op as the yamux
  client. Either side opens streams. Each is an ordinary HTTP/1.1 connection.
- op opens `bulk` once `interactive` is up. They reconnect separately, and losing
  `bulk` leaves the machine connected.
- Both sides send yamux keepalives every 15 seconds.
- On `bulk`, op ends a response when muxplane reads none of it for 2 minutes. The
  response is then visibly incomplete.
- The newest connection for a machine and channel wins. muxplane closes the older
  one with code 4409.
- muxplane refuses a bad credential with HTTP 401 or 403, and ends a live
  connection whose credential was revoked with code 4401.
- Requests to op need no API token. For another machine, muxplane sets
  `X-Op-Caller-Machine` and, if known, `X-Op-Caller-Session`, and removes any the
  caller sent. op ignores both on its listener.
- op posts notifications to `/api/op/notify`, with the body of the `webhook`
  provider plus an `id`. muxplane knows the machine from the connection. A fallback
  webhook repeats the same `id`, because op cannot tell whether a notification
  whose answer was lost had arrived; muxplane should ignore a repeated one.

This replaces `server.state.parentUrl`, `parentEventsUrl`, and `parentToken`,
which posted snapshots and listened for commands. Those settings are ignored with
a warning. Read [`GET /v1/state`](orchestrator-state.md) instead.
