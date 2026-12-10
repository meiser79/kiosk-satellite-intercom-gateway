# Intercom Gateway for Kiosk Satellite

Open **Intercom Gateway** in the sidebar (ingress). There you enter:

1. the **intercom key** (the same one the kiosks use under Intercom; make it long and random,
   since every kiosk, intercom and line shows anyone on the network a short hash of it),
2. the **PBX** (Asterisk), and
3. per **bridge** the SIP account and the kiosks that should ring.

Kiosks on the same network show up under **Kiosks on the network** (mDNS). Pick a bridge
under *Add to bridge* and press **Save**. A kiosk added this way is called where it announces
itself, so it keeps working when its IP address changes. A kiosk only announces itself when its
*Remote management* and *Find other kiosks* are on. Kiosks in another VLAN (mDNS does not cross
routers without a reflector) can still be added to a bridge by hand with host and port.

The configuration lives in `app_config` (`config.json`) and survives updates.

On each kiosk, *Remote management* and *Intercom* must be on. The gateway detects the kiosk's
*Encrypt communications* setting by itself and follows it per kiosk.

Ports: SIP socket (default UDP 5070), RTP 10000–10100/UDP, kiosk callbacks TCP 2325 and 2326,
relay intercoms TCP 2330–2349 (see below), mDNS UDP 5353 (listening is optional: when another
responder holds it, the gateway asks every 30 s). The HA app uses the host network because
SIP/RTP and the kiosks' callbacks need the real LAN address.

Audio: allow **G.722** for the bridges' extensions in the PBX (in Asterisk
`allow=g722,ulaw,alaw`) for wideband audio; the kiosks record and play at 16 kHz, as G.722 does. Without
it the gateway uses G.711 (ulaw/alaw) at 8 kHz.

## Calling out

Under **Calling out** each **line** is an extra kiosk the kiosks and intercoms list, at home over
mDNS and away from home through the relay. A call to it goes from the SIP account of the line's
bridge to the line's number on the PBX; the PBX shows that account as the caller, and the caller's
name as its display name. The number must be dialable from that account's context. A line takes no
announcements and no video; turning it off or deleting it takes it off the lists again.

Kiosk Satellite's call does not say whom it calls, so each line has two ports of its own, one
plain and one with TLS. The gateway gives them out right after the relay's port range, from 2350
with the default range, and a line keeps them; when the relay's range changes, the lines get new
ports right after it. Up to 16 lines.

## Calls away from home (relay)

With the gateway, the [Intercom Satellite](https://github.com/meiser79/intercom-satellite) Android
app and the [Intercom Satellite Desktop App](https://github.com/meiser79/intercom-satellite-desktop)
for Linux also work outside the home network, over mobile data or another network. The intercom connects to
the gateway through Home Assistant: the same address and sign-in you use for Home Assistant on the
road (Nabu Casa or your own reverse proxy). No port is opened to the internet, and no VPN is needed.

Through the relay the intercom calls the kiosks and the kiosks call the intercom, video calls included,
and the bridges call it too. At home the intercom reaches the kiosks directly, and the relay
pauses by itself.

### What you need

- Home Assistant reachable from outside over `https://`, with WebSockets (Nabu Casa does this).
- Behind your own NGINX, both timeouts raised for Home Assistant; with the default of 60 s, a
  quiet tunnel drops every minute or so:
  ```
  proxy_read_timeout 600s;
  proxy_send_timeout 600s;
  ```
  With the *NGINX Home Assistant SSL proxy* app, put these two lines into
  `/share/nginx_proxy/nginx_proxy_default_relay.conf`, set `customize` → `active: true`,
  `default: nginx_proxy/nginx_proxy_default*.conf` and `servers: nginx_proxy/servers/*.conf` in
  the app's configuration and restart it. Step by step in
  [docs/Onboarding.md](https://github.com/meiser79/intercom-gateway/blob/main/docs/Onboarding.md#reverse-proxy-raise-the-timeouts-not-with-nabu-casa).
- A Home Assistant user for the intercom. It does not have to be an administrator, and the gateway
  does not have to show in the sidebar. Create a **long-lived access token** for it under
  *Profile → Security*.
- The same intercom key in the gateway, the kiosks and the app.

### Setting up

1. On the gateway's page, under **Relay**, note the **App slug**. Leave the **relay ports** at
   2330–2349 unless they clash with something; each connected intercom takes one of them.
2. In the app, under *Settings → Calls away from home*, turn it on and enter the Home Assistant
   address (e.g. `https://ha.example.org`) and the token.
3. Connect the intercom to the home network once: the gateway announces its app slug there, and the
   app takes it by itself. Away from home, paste the slug from the gateway's page instead.

The app shows *Connected: N kiosks, reachable at port P.* when the relay is up, and *At home: the
kiosks are reached directly.* when it pauses.

### On the gateway's page

- An intercom in the relay shows under **Kiosks on the network** as *via relay*, at the gateway's own
  address and the intercom's port. Add it to a bridge like a kiosk; the bridge then calls it through
  the relay too.
- The log shows each intercom that connects (Home Assistant user, address, port) and why it
  disconnected: closed by the app (paused, stopped, reconnecting), a broken connection, or ended
  by the gateway.

### Security

- Home Assistant signs the intercom in; the gateway takes only intercoms whose token matches the
  intercom key.
- Through the relay an intercom reaches only the kiosks the gateway knows and the gateway's own intercom
  ports, never anything else on the home network.
- Only Home Assistant administrators can open and change the gateway's settings. Other users get
  the relay only.

### When it does not connect

| The app shows | Check |
| --- | --- |
| Home Assistant rejected the token. | The token, and that its user still exists. |
| The gateway app is not known yet. | Connect to the home Wi-Fi once, or enter the slug from the gateway's page. |
| The gateway app was not found. | The slug, and that the gateway is installed and started. |
| The gateway refused the intercom: the intercom key differs. | The intercom key in the app and the gateway. |
| Home Assistant answered with HTTP … | The address: it is the one you open Home Assistant at from outside. |
| The connection to the gateway failed. | That the gateway is up to date. |
| Connected, but drops every minute | `proxy_read_timeout` and `proxy_send_timeout` in your reverse proxy (see above). |

How the relay works is described in [docs/Relay.md](https://github.com/meiser79/intercom-gateway/blob/main/docs/Relay.md).
