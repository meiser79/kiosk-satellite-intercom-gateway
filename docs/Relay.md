# Relay for Intercom Satellite – concept

As of 2026-12-04

## Goal and overview

Intercom Satellite should call kiosks and take their calls outside the home Wi-Fi too. For that, the Intercom Gateway for Kiosk Satellite app becomes a relay. The intercom reaches it through Home Assistant ingress; Kiosk Satellite itself does not change.

**Requirements**

- No additional port open to the internet: access only through Home Assistant's external address (Nabu Casa or your own reverse proxy).
- Sign-in with the HA account, plus the intercom key as before.
- Calls, announcements and video work on the road as they do on the LAN.
- On the home Wi-Fi the app keeps connecting directly, without going through the gateway.

**Not goals (for now)**

- Push through Google FCM: the app stays free of Google services and cloud accounts.
- A relay without Home Assistant: the gateway is a Home Assistant app only.
- Changes to Kiosk Satellite.

## Architecture

On the road, the intercom opens a single WebSocket tunnel to the gateway. On the LAN, the gateway stands in for the intercom; to the kiosks it looks like an ordinary peer.

```
               wss, internet                  ingress                         LAN
┌────────────────┐       ┌───────────────────┐       ┌─────────────────────┐       ┌─────────────────┐
│ Intercom, away │ ◀───▶ │ Home Assistant    │ ◀───▶ │ Gateway app         │ ◀───▶ │ Kiosks          │
│ tunnel client  │       │ Nabu Casa / proxy │       │ tunnel endpoint     │       │ Kiosk Satellite │
│ local proxy    │       │ TLS + sign-in     │       │ mDNS for intercoms  │       │ unchanged       │
│ server :2324   │       │ ingress           │       │ port P per intercom │       │                 │
└────────────────┘       └───────────────────┘       └─────────────────────┘       └─────────────────┘
         ┆                                                                                  ▲
         └┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄ on the home Wi-Fi: direct, as today ┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┄┘
```

Only the app and the gateway are new. On the home Wi-Fi the app connects to the kiosks directly, as it does today.

## Gateway: tunnel endpoint behind ingress

The gateway gets a WebSocket route `/relay/tunnel` on the ingress port 8099. Each connected intercom has exactly one tunnel, which carries its TCP connections side by side.

- **Reachability:** Ingress requests come from `172.30.32.2`, the only client the UI port answers. Not `127.0.0.1`: with host networking that is the HA host, where any process or other app could send ingress's user headers itself. The route sits next to the UI and needs no extra port.
- **Sign-in in two steps:** Home Assistant checks the HA account. The app then sends a hello message with the intercom's id, its name and an HMAC token over the intercom key, as `IssueToken` already produces. Without a valid token the gateway closes the tunnel, and also when the token names another intercom than the hello, so a token of one's own cannot push another intercom's tunnel out.
- **Who is connected:** The gateway records the HA user from the `X-Remote-User-Name` header with the intercom and shows both in the UI.
- **Multiplexing:** Binary WebSocket messages with a short header: type (1 byte: `open`, `opened`, `data`, `close`) and stream id (4 bytes). Each stream is a raw TCP connection. The app numbers its streams odd. Even ids are the gateway's, for connections from a kiosk to the intercom: it sends `open` with the kiosk's IP address in place of a target, the app connects to its own server and answers `opened` or `close`. The app keeps the address for that connection, so it can tell the kiosk's identity probes apart through the tunnel and show each kiosk its own Do not disturb, e.g. in quiet hours with exceptions. At most 64 streams per intercom. The intercom's bytes for a kiosk wait in a queue per stream, so the tunnel never waits for one kiosk and the other streams and the keepalive go on; when a kiosk takes nothing for 3 seconds, or more than 4 MB wait for it, its stream alone is closed. The gateway does not need to understand the HTTP, WebSocket or audio inside, so video works with no extra effort.
- **Limited targets:** The gateway opens outgoing streams only to kiosk addresses it knows from mDNS or from a bridge, and there only to the admin port and the call port the kiosk names in its identity: a kiosk's call port may differ from its admin port, so the gateway asks the kiosk for it once a stream wants another port (and asks again after 10 minutes, or 15 seconds after a mismatch). No stream reaches an address of the gateway's own host, such as loopback, link-local or another of its interfaces, nor the containers on it (the Supervisor's network 172.30.32.0/23 and the networks of the host's container bridges, except the network the gateway's LAN address is in), even when mDNS names a kiosk there. Asking for the call port takes at most 3 seconds and the connection at most 6, within the 10 seconds the app waits for its stream to open. Besides, it lets the intercom reach the gateway's own intercom ports (2325, 2326) at its LAN address: a bridge calling the intercom gives that address for the answer, the hangup and the call's other signals. It also lets it reach the ports of the lines that are on, the kiosks for calling out, at that address. On that address it also lets an intercom reach the other intercoms' ports P, and no other port, since Home Assistant and its apps listen there too. So it never becomes an open proxy into the home network.
- **Intercoms among each other:** Each intercom's list holds the other intercoms in the tunnel, at the gateway's LAN IP and their port P, as the kiosks reach them; never itself. Two intercoms away from home, or an intercom and the Desktop App, so see and call each other through the gateway. An intercom that comes or goes reaches the others' lists at once, not only with the next look every 30 seconds. An intercom at home with its relay paused is on the list from mDNS like a kiosk. An intercom that calls another through the gateway reaches it from the gateway's LAN IP, since the gateway dials port P itself: the called intercom does not know who asks for its identity and gives the general answer, as to any unknown asker. The call itself names the caller's id, so quiet hours with exceptions still let the right intercom through.
- **Control messages:** WebSocket text messages with JSON, apart from the frames. The app starts with `hello` (id, name, version, `tls`, a token for the call id `relay`); `tls` says whether the app's server uses TLS. The gateway answers `welcome` with the kiosk list and the relay port P, `port: 0` when no port was free. When the list changes it sends `kiosks`. The app's keepalive `ping` is answered with `pong`. A tunnel that stays silent for 20 minutes, no keepalive and no WebSocket ping, is given up: an intercom gone from the mobile network without a close would otherwise keep its port and its announcement, and the kiosks would show it reachable.
- **For every HA user:** The HA app sets `panel_admin: false`, so users without admin rights get an ingress session too. The gateway still serves its UI and API only to users whose `X-Remote-User-Groups` include `system-admin`. Ingress overwrites that header; a forged one does not get through (tested).

## Gateway: mDNS stand-in and a port per intercom

For each connected intercom, the gateway opens its own port P on the LAN and announces the intercom there over mDNS. The kiosks then take it for an ordinary peer. This matches what `FleetDiscovery.kt` and `intercom_manager.dart` in Kiosk Satellite expect:

- **Announcement:** `ks-<intercom-id>._kiosk-satellite._tcp.local` with PTR, SRV, TXT (`id`, `name`, `version`, `port=P`, and `tls=1` only when the app's server uses TLS) and an A record with the gateway's LAN IP. The gateway takes that from the SIP setting "local IP", else from the interface multicast leaves from. The kiosk takes the address from the A record and keys peers by `id`, so several intercoms behind one IP are fine. The gateway does not take its own announcements from the network; it lists the intercoms in the tunnel itself, at its LAN IP and port P and marked *via relay*, so bridges find them and call them there.
- **Timing:** Twice, a second apart, when the intercom connects, then every 30 seconds, and at most once a second when a kiosk asks. A kiosk drops a peer after three missed announcements (100 s).
- **Disconnect:** When the tunnel ends, the gateway sends a goodbye (TTL 0) right away and closes port P. The kiosk then shows the intercom as offline. When the gateway app stops, it sends the goodbye for every intercom in the tunnel and for its own record, and announces nothing after it. An intercom whose close got lost, e.g. with the mobile network as it joined the home Wi-Fi, announces itself on the home network: the gateway then pings it through the tunnel, and if no pong comes within 5 seconds, ends the tunnel at once, rather than after 20 silent minutes, and sends no goodbye, which would take the intercom's own records of the same name back. An intercom that answers keeps its tunnel: it uses the relay on purpose, e.g. over mobile data while it is still connected to the Wi-Fi. It is asked once per tunnel, and once more after the tunnel was resumed over another network.
- **Forwarding:** Every TCP connection on port P becomes a new even stream in the tunnel. The app connects it to its own server on `127.0.0.1:2324`. The gateway passes the kiosk's bytes on only after `opened`; on `close`, or no answer within 10 s, it closes the kiosk's connection.
- **Ports:** The range 2330 to 2349 by default, set on the gateway's settings page (at most 1000 ports). After a change, intercoms whose port lies outside the new range are disconnected and get a new port when they reconnect. An intercom gets its last port again when it is free, so the kiosk need not check it again after a reconnect. When an intercom connects again, the gateway waits for the old tunnel to give its port back. With no port free, `welcome` says `port: 0`: calls from the intercom work, calls to it do not.
- **No rewriting in the gateway:** In relay mode the app itself puts port P in its identity response and in `from.port`. For the sender's address, the kiosk takes the real source IP anyway, which is the gateway's.

## App: sign-in, tunnel client, switching

The app gets a tunnel client that sits in front of `Engine` and `IntercomServer`. Both stay largely unchanged.

- **Settings:** The external HA address and a long-lived access token, which the user creates in HA under *Profile → Security* and pastes into the app. There is no OAuth sign-in.
- **Storage:** The HA token is encrypted with a key in Android Keystore like the intercom key, left out of settings exports and backups, and can be revoked in HA under *Profile → Security*.
- **Ingress session:** The app uses HA's WebSocket commands that users without admin rights may use too. `supervisor/ingress/info` with the HA app's slug returns the ingress path, `supervisor/ingress/session` the session, and `supervisor/ingress/validate_session` keeps it valid; it lasts 15 minutes from the last check. The Android app checks every 6 to 14 minutes with its keepalive, through a short sign-in, and closes the connection to HA once the tunnel is up, because HA pings an open WebSocket every minute. The Desktop App keeps it open and checks every 60 seconds. The app opens the tunnel on `wss://<ha><ingress path>/relay/tunnel` with the `ingress_session` cookie. `supervisor/api` is out, it is admin-only. The gateway tells the app its slug; the app does not search HA for it. The HA app learns its own slug from the Supervisor at `/addons/self/info`, which every app may read without extra rights, and announces itself over mDNS as `intercom-gw-<id>._intercom-gw._tcp.local` with `slug=<slug>` in the TXT record (every 30 s and on queries, like the intercoms). The app browses for that service next to the kiosks, saves the slug, and reconnects the relay when it changes. So the app has to be on the home network once after the HA app is installed; failing that, the gateway's settings page shows the slug with a copy button, and the app's remote access settings have a field for it.
- **Outgoing:** In relay mode a local SOCKS5 proxy on `127.0.0.1` sends every connection as a stream into the tunnel. It takes only the app itself: it asks for a user name and password (RFC 1929), the password a secret made at each start. OkHttp reaches it through its own socket factory, which does that handshake, with `Proxy.NO_PROXY` so a system proxy stays out, and a DNS that leaves the kiosk's name to the gateway. `Engine` keeps calling kiosks at their LAN addresses.
- **Incoming:** The client connects streams from the gateway to `127.0.0.1:2324`, the existing `IntercomServer`.
- **Relay mode in `Engine`:** While the tunnel is up, the kiosks from the gateway's list join the kiosk list, marked as reached through the relay; only those use the SOCKS proxy, the TLS certificate check included. Toward them the identity response and `from.port` name port P instead of 2324. A call through the tunnel arrives from `127.0.0.1`; the app reaches that kiosk at the LAN address from the gateway's list, through the relay.
- **Switching:** A kiosk found over mDNS is reached directly and replaces a relayed entry. Once a kiosk answers directly, the app pauses the tunnel and the gateway sends its goodbye; when no kiosk answers directly any more (checked every 20 seconds), the tunnel comes back. Open: right after returning home the gateway's announcement and the intercom's own both exist until the first kiosk has answered directly, and a kiosk that takes the goodbye last may show the intercom offline until the intercom's next announcement.

## Desktop App

Intercom Satellite Desktop (Qt, Linux) has the same relay client, `Relay` in `src/Relay.cpp`, with the same tunnel protocol, problem codes, pausing at home and close reasons.

- **Settings:** HA address, token and slug in `~/.config/intercom-satellite/settings.conf`, which only the user can read, like the intercom key. The slug comes from the same mDNS announcement `_intercom-gw._tcp`.
- **Outgoing:** A local SOCKS5 proxy on `127.0.0.1` that, as on Android, takes only the app itself, by a user name and a secret made at each start. Only kiosks marked as reached through the relay get it: a second `QNetworkAccessManager` for their requests, `QWebSocket::setProxy` for the call's audio and video, and the TLS certificate check through the proxy too.
- **Incoming:** Streams from the gateway go to the app's own server on `127.0.0.1`, at 2324, or 2325 with TLS.
- **Reachability:** A computer has no Doze, so it pings every 30 seconds: Home Assistant with WebSocket pings, the gateway with `ping` in the tunnel, and confirms the session with `validate_session` every 60 seconds. A gateway that does not answer within 15 seconds is gone, and the tunnel opens anew; so is Home Assistant when it answered pings before, since a proxy in front of it may keep pings to itself. A new network, a network that is back, or a gap in the pings longer than a minute (standby) first asks the kiosks from the relay directly at their LAN addresses; one that answers takes the relay into its pause at home, and the window switches to the local address once, without the tunnel coming back in between. Their answer counts as their check: kiosks answer one identity request a second from an address. Otherwise the tunnel connects again after 4 seconds, without waiting for the backoff. Qt's `QNetworkInformation` reports the network. During a call, a change of network and the pause at home wait for its end, as on Android.
- **Tests:** `tests/relay_test.cpp` against a simulated HA and gateway: sign-in, slug, refusals, streams both ways, SOCKS, pausing and reconnecting.

## Carrying a call over a change of network

The kiosks cannot be changed, so the tunnel carries its streams over a change of network, not the call itself: a stream is a TCP connection between a kiosk and the intercom, and both its ends stay open while the tunnel is opened anew.

- **Session:** The welcome carries `"session"`, a random value that only this intercom learns.
- **Acknowledging:** A new frame `ack` (type 5) carries, for one stream, how many bytes of its data arrived so far (8 bytes, big endian). Each side sends it after every 64 KB and once a second for a stream with bytes not yet acknowledged. The sender keeps what is not acknowledged yet, at most 8 MB per tunnel; a stream that needs more is closed.
- **Losing the tunnel:** When the tunnel breaks, i.e. not closed on purpose by either side (the gateway ends a tunnel on purpose with a normal close and the reason, e.g. when its port is outside a new range, so the app connects anew rather than resuming), the gateway keeps it for 30 seconds: port P, the announcement and the kiosks' connections stay; what the kiosks send is kept, new connections on P are refused. The intercom keeps its connections to its own server and opens a new tunnel at once, over whatever network there is.
- **Resuming:** The new hello carries `"resume": "<session>"` and `"got"`, for each open stream the bytes that arrived. The gateway takes the new connection into the old tunnel, also when it had not noticed the old one break yet, and answers with `"resumed": true` and its own `"got"`. Both then send again what the other has not received, before anything new. A stream only one side still knows is closed. A session the gateway no longer has (after 30 seconds, after a restart) gets an ordinary welcome, and the intercom closes its streams.
- **What the kiosk sees:** A pause of a few seconds on its open connection; the call sockets have no ping of their own, so the kiosk waits. Video limits itself to 6 frames ahead; the audio sent meanwhile, about 32 KB per second, arrives late as a burst, and both sides drop audio that does not fit their queue, so the call is back on time at once.
- **Not covered by the tunnel:** A direct call on the home Wi-Fi that leaves the house, and streams opened while the tunnel was gone. The kiosk carries those itself, see *Resuming a direct call*.

### Resuming a direct call

Kiosk Satellite 2026.12.5 takes a call back on a new connection ([Resuming a call](https://github.com/jxlarrea/kiosk-satellite/blob/main/docs/intercom.md#resuming-a-call), from [issue #1748](https://github.com/jxlarrea/kiosk-satellite/issues/1748)). A kiosk that can do it reports `resume: true` in its identity. The app and the Desktop App use it for calls, not for announcements:

- **Saying so:** To such a kiosk the app sends `"reconnects": true` in `from` when it calls, and in its answer when the kiosk calls. The kiosk then pings the call's sockets every 5 seconds and holds the call for 30 seconds when the voice link closes without an `end`.
- **Losing the link:** The app takes the voice link for lost when it closes without an `end` frame, also when the kiosk closed it after a missed pong; the Desktop App also when its own pings go unanswered for 12 seconds. A change of the default network does the same at once for a call reached directly. The call stays up and shows *Reconnecting …*; after 30 seconds without a new link it ends with *The connection was lost*.
- **Resuming:** The app sends `{"action": "resume", "from": {"port", "tls"}}` over the path to the kiosk there is now: directly on a local network, else through the relay with port P. It tries again every 2 seconds until the kiosk answers, and at once when the tunnel comes up or its kiosk list changes, so a call that leaves the Wi-Fi is heard again about 2 seconds later. `resumed` moves the call there: the app opens the audio socket again, and the video socket if the call had one. `gone` ends the call. While the call still rings, resume only moves the signals.
- **Lines and bridges:** The gateway takes resume back as a kiosk does. A line reports `resume: true` in its identity, so the app calls it with `reconnects`. A bridge's call says `"resume": true` in `from`, as the gateway is no listed peer, and the app answers with `reconnects`. Not being listed, the gateway is resumed at the call's own address, its signal port on the LAN: directly on a local network, else through the relay, which reaches the gateway's own ports. For such a call the gateway pings the voice socket every 5 seconds and holds the call for 30 seconds when it closes without an `end`; the SIP call stays up meanwhile. Resume moves the signals to where it came from; for a bridge, the app opens the audio socket again on the gateway's signal port (2325, or 2326 with TLS), `/api/intercom/audio/<id>`. Announcements are not resumed.

## Call flows

In both directions the kiosk sees the gateway as the peer. Tokens, signals and audio pass end to end between app and kiosk, unchanged.

**Intercom calls a kiosk**

1. The app knows the kiosk from the gateway's kiosk list.
2. `Engine` sends `POST /api/intercom/call` to the kiosk's LAN address. The local proxy puts the connection into the tunnel, and the gateway opens it to the kiosk.
3. The call carries `from.port = P`. The kiosk keeps the gateway's IP and port P as the peer.
4. The kiosk sends its answer, hang-up and other signals to gateway:P. The gateway passes them through the tunnel to `IntercomServer`.
5. Audio and video WebSockets go through the tunnel as streams the same way.

**Kiosk calls the intercom**

1. The gateway announces the intercom over mDNS, and the kiosk queries `GET /api/intercom/identity` at gateway:P. The app answers through the tunnel with port P.
2. The kiosk sends `POST /api/intercom/call` to gateway:P. The app rings, and `wakeForIncoming` keeps the CPU awake for a moment.
3. Answering, audio and video go through the tunnel as above.
4. When the intercom is not connected, there is no announcement, and the kiosk shows it as offline.

## Reachability and battery

On the road the intercom is reachable only while the tunnel is open. This is the most expensive part of the concept and has to be measured.

- **Doze:** The app is already exempt from battery optimization, so it keeps network access in Doze.
- **Keepalive (done):** Mobile carriers' NATs close quiet connections after a few minutes, so the app sends `ping` into the tunnel every 4 minutes, which the gateway answers with `pong`; inexact, Android may deliver it up to 7 minutes apart, still below the proxy's 10 minutes. `AlarmManager.setAndAllowWhileIdle` sets the timer only while the relay is wanted (not off, not paused at home), because threads and OkHttp's ping interval do not run while the CPU sleeps; OkHttp's pings every 30 seconds are gone. A wake lock of at most 40 seconds covers the keepalive. Without a pong within 15 seconds the tunnel is gone and is opened anew. Every other keepalive or so confirms the ingress session through a short sign-in. Exact alarms would need another permission, which we avoid. The interval is adjusted after measuring.
- **Waking for calls:** Data arriving on the socket wakes the device. The app then takes the short wake lock from `wakeForIncoming`; during the call `stayAwake` keeps the CPU awake. This fits the change from 1.0.1.
- **Reconnecting (done):** On a change of the default network the kiosks at home are tried or shown as unreachable, and mDNS resolves again on a local network. On a Wi-Fi the kiosks from the relay are first asked directly at their LAN addresses; one that answers takes the relay into its pause, so back home the tunnel does not come up again only to go down at once. Otherwise the tunnel is opened anew after 4 seconds. A kiosk mDNS finds keeps what the list showed until its check settles. After a drop the pause grows from 5 seconds to 5 minutes; while the intercom sleeps the next keepalive alarm cuts it short. During a call, neither a change of network nor the pause at home touches the tunnel: the call keeps its path, e.g. the tunnel over mobile data, which Android keeps up next to the Wi-Fi, and both are caught up 2 seconds after the call, once the hangup went out. A tunnel that came up after the change, e.g. for a call that moved into it, already runs on the new network and is kept. A call whose path is gone is resumed on the new one, see *Resuming a direct call*. `ConnectivityManager.NetworkCallback` reports network changes, so `ACCESS_NETWORK_STATE` is back in the manifest.
- **Regular checks (done):** The app checks its kiosks every 20 seconds. Kiosks behind the relay are checked only while the app is on screen, and once when the tunnel comes up or the gateway's kiosk list changes; otherwise each check would go through the tunnel over mobile data and keep the radio up. On mobile data alone the kiosks on the home network are not tried, only shown as unreachable, and mDNS does not resolve again. On a Wi-Fi, the kiosks from the relay are also asked directly once a minute while the intercom is awake, and on each keepalive alarm before the keepalive while it sleeps, so the app notices it is home even when no change of network told it, e.g. when the tunnel came up over mobile data just before the Wi-Fi took over. Whether the intercom takes calls (notification, widgets, tile) is no longer polled every 5 seconds but checked on events: settings, Android's Do not disturb, screen on, and the end of a snooze or the quiet hours.
- **Wi-Fi locks (done):** The Wi-Fi lock that kept Wi-Fi out of power save is held only from the ring to the end of a call; calls coming in still arrive between calls, a moment later. Since Android 14 `WIFI_MODE_FULL_HIGH_PERF` is replaced by `WIFI_MODE_FULL_LOW_LATENCY`, which works only with the screen on and the app in the foreground. There is no multicast lock: NsdManager answers the kiosks' mDNS queries while the intercom sleeps, and a restarted Echo Show found the sleeping intercom at once without it.

## Reverse proxy: idle timeouts

A reverse proxy in front of Home Assistant can close the tunnel when nothing passes for a while. The keepalive interval must stay below that limit.

- **NGINX Home Assistant SSL proxy app:** Its template (`nginx.conf.gtpl` in `home-assistant/app-nginx-proxy`) sets no `proxy_read_timeout`, so nginx's default of 60 seconds applies. A tunnel that is quiet for 60 seconds would be closed.
- **Fix without changing the app:** The template includes a file of your own in its server block, and `location /` inherits its settings:
    1. Create the folder `/share/nginx_proxy/` and in it `nginx_proxy_default_relay.conf` with these two lines:
       ```nginx
       proxy_read_timeout 600s;
       proxy_send_timeout 600s;
       ```
    2. In the NGINX app's configuration, set `customize.active: true`, `default: nginx_proxy/nginx_proxy_default*.conf` and `servers: nginx_proxy/servers/*.conf`, so the file is not read a second time as a server of its own.
    3. Restart the NGINX app.
    4. Step by step: [Onboarding.md](Onboarding.md#reverse-proxy-raise-the-timeouts-not-with-nabu-casa).
- **Effect:** Quiet connections then last 10 minutes instead of 60 seconds. The HA frontend is not affected, since it pings more often anyway.
- **Fallback:** The gateway's ping interval is configurable. Pinging every 50 seconds works without changing the proxy, but wakes the intercom each time and costs noticeable battery.
- **Documentation:** The gateway's docs describe this setting for the NGINX app; other proxies need the same kind of change.
- **Tested:** Without the change, a quiet connection dropped between 30 and 90 seconds. With 600 s it held for 9 minutes, so HA Core and the Supervisor do not close it within that time.

## Security

From outside, only Home Assistant is reachable, as it already is today. The relay adds no public port.

- **Two keys:** Only someone with a valid HA token who also knows the intercom key gets into the relay.
- **Encryption on the road:** TLS from Home Assistant (Nabu Casa or a reverse proxy) up to ingress. On the LAN, traffic runs as today, encrypted only when the kiosks use TLS.
- **No open proxy:** The gateway opens streams only to known kiosks and, on its own address, to its intercom ports and the intercoms' ports P, not to other devices on the home network or other services on the Home Assistant host.
- **Ports on the LAN:** Port P is as reachable on the home network as port 2324 on the intercom is today. Every call on it still needs a token signed with the intercom key.
- **Revoking:** A lost intercom is locked out by deleting its HA token in Home Assistant. The gateway's UI shows which HA user connected which intercom and can close single tunnels.
- **The key's limits:** It signs, it does not encrypt. Anyone on the LAN who knows the key can call, as before.

## Results of step 1

The path through ingress works for every HA user once the NGINX app's timeout is raised. Tested on 2026-12-04 with a probe tool and test routes (`/relay/ping`, `/relay/echo`) that were removed again once the tunnel worked.

| Question | Result |
| --- | --- |
| Sign-in with a long-lived token | works, for admins and normal users |
| Ingress session without admin rights | works through `supervisor/ingress/session` when the HA app sets `panel_admin: false`; `supervisor/api` is admin-only |
| Ingress path without admin rights | `supervisor/ingress/info` returns it |
| Headers from ingress | `X-Remote-User-Id`, `-Name`, `-Display-Name`, `-Groups` (`system-admin` or `system-users`), `X-Real-Ip` |
| Forged admin header | overwritten; the settings still answer 403 |
| Quiet connection, NGINX unchanged | drops between 30 and 90 s |
| Quiet connection, NGINX at 600 s | holds for 9 minutes; the session stays valid with `validate_session` every 60 s (tested for 16 minutes) |

## Results of steps 2 to 5

Tested on 2026-12-04 with a Pixel 9a (app `1.0.2-relay11`), seven kiosks including an Echo Show, and the gateway `0.1.6-relay10` behind the NGINX app.

| Question | Result |
| --- | --- |
| Finding the gateway app's slug | the gateway announces it over mDNS (`_intercom-gw._tcp`); no search through `get_panels` or `get_states` |
| Kiosk list over the relay | the gateway's kiosks appear in the app, the intercom itself left out |
| Intercom calls a kiosk over mobile data | works |
| Kiosk calls the intercom over mobile data | works |
| Kiosks' identity probes through the tunnel | all come from `127.0.0.1`; with the relay on the app no longer limits them to one per second, otherwise all but one kiosk showed the intercom as checking |
| Wi-Fi to mobile data | the kiosks show the intercom as checking for a moment, then reachable |
| Mobile data back to Wi-Fi | the tunnel pauses, the app shows it, the intercom is called directly |
| Intercom away in the gateway's kiosk list | listed under *Kiosks on the network* as *via relay*, at the gateway's LAN IP and port P; its bridge shows it as found |
| Video call between intercom and kiosk over mobile data | works |
| Someone else's Wi-Fi (an intercom's hotspot on mobile data) | calls work both ways; the relay stays up, as no kiosk answers directly there, and the app shows *Via Home Assistant* |
| Bridge (Asterisk) calls the intercom over mobile data | works, sound both ways; needs the gateway's own intercom port open in the tunnel, else the call ends as soon as it is answered |
| Why a tunnel ended | the gateway logs it: closed by the app with its reason (paused, stopped, reconnecting), broken connection, or ended by the gateway |

## Open questions and tests

These points cannot be settled from the code and must be tested on a real installation before building.

- [ ] Does the tunnel with keepalive hold for hours, on a mobile network too?
- [ ] Nabu Casa, not testable here, waiting for a user who has it: does it close quiet connections, and is its bandwidth enough for video? Audio needs about 256 kbit/s each way.
- [x] Which fields of the identity response name the call port? `endpoint.port`; through the relay it names P (tested).
- [x] How long does switching between relay and LAN take? A moment either way (tested); duplicate announcements of the same id did not show.
- [ ] Which keepalive interval keeps the connection open on German mobile networks, and how much battery does it cost per day?
- [x] How long does a kiosk wait on a call's connection that delivers nothing before it hangs up? It does not: its call sockets have no ping and end only when closed (read in its code).

## Implementation steps

Settle the ingress questions first, then build the gateway with a test client, and only then the app. *Done* marks a step that is built and tested on a real installation.

1. **Check ingress (done):** A small test app, or a branch of the gateway, with an echo WebSocket route. Use it to test the session, admin rights and how long a connection holds through our own public access with the NGINX app.
2. **Gateway, tunnel (done):** Route `/relay/tunnel`, hello with token check, streams, control messages. Tests in `tests/` with a simulated intercom.
3. **Gateway, mDNS and ports (done):** Announcement per intercom, goodbye, port range, forwarding on port P. Tested with a simulated intercom and kiosk; whether a real kiosk reads the announcement shows only in the test with the app.
4. **App, tunnel client (done):** Settings with HA address and token, local SOCKS proxy, streams to the app's own server (2324, or 2325 with TLS). Tested against a simulated HA and gateway. Until step 5, all kiosk connections go through the tunnel while it is up, at home too.
5. **App, relay mode (done, tested with real kiosks):** Port P in identity and `from.port`, kiosk list from the gateway, calls through the tunnel mapped to the kiosk's LAN address, switching between LAN and relay.
6. **App, reachability (done):** Keepalive through `AlarmManager` with `ping`/`pong` in the tunnel, the session confirmed through a short sign-in, reconnecting on network changes, `ACCESS_NETWORK_STATE` back in the manifest.
7. **Field test (in progress: battery over a day, two intercoms away):** Mobile network, our own public access with the NGINX app, video, one day of battery measurement. Nabu Casa once a user can test it.
8. **Desktop App, relay (done):** The same client in Qt, see *Desktop App*.
9. **Wrap-up:** Documentation in both repositories, releases of the app and the gateway.
10. **Calls across a change of network (in progress: field test):** See *Carrying a call over a change of network*; built in the gateway, the app and the Desktop App.
11. **Resuming a direct call (in progress: field test):** See *Resuming a direct call*; built in the app and the Desktop App against Kiosk Satellite 2026.12.5. Tested with a simulated kiosk in the app's unit tests.
