# Getting started: Intercom Satellite and the Intercom Gateway

This guide takes you from nothing to a working setup in three parts:

1. **[Intercom Satellite](https://github.com/meiser79/intercom-satellite)** on your Android phone: call your kiosks and take their calls at home.
2. **Intercom Gateway for Kiosk Satellite** in Home Assistant: ring the kiosks from your SIP phone system (Asterisk), and call out from the kiosks.
3. **Calls away from home**: the phone reaches the kiosks through Home Assistant over mobile data or any other network.

Part 1 works on its own. Part 2 needs Home Assistant (with the app store) and, for SIP calls, an Asterisk or other SIP PBX. Part 3 needs part 2, but not the PBX.

```
                       home network
  ┌──────────────────────────────────────────────────────┐
  │  Phone (Intercom Satellite) ──────────▶ Kiosk(s)     │   part 1
  │                                          ▲           │
  │  Asterisk ── SIP/RTP ──▶ Gateway ────────┘           │   part 2
  │                           ▲  (Home Assistant app)    │
  └───────────────────────────┼──────────────────────────┘
                              │ WebSocket through Home Assistant
  Phone away from home ───────┘                              part 3
```

## Before you start

- One or more kiosks running [Kiosk Satellite](https://github.com/jxlarrea/kiosk-satellite).
- An Android phone with Android 12 or later, on the same network as the kiosks. Guest networks with client isolation block calls.
- An **intercom key**: a long, random secret that the kiosks, the phone and the gateway all share. Anyone on the network sees a short hash of it, so do not pick a short one. A password manager's generator does the job.

### Prepare each kiosk

In Kiosk Satellite on every kiosk:

1. Turn on **Remote Administration**.
2. Turn on **Find other kiosks**, so the kiosk announces itself on the network (mDNS).
3. Turn on **Intercom** and set the same intercom key on every kiosk.

If you use **Encrypt communications** (TLS), use it the same way on all kiosks; the phone has to match it, the gateway follows each kiosk by itself.

## Part 1: Intercom Satellite on the phone

### Install

1. On the phone, open the [latest release](https://github.com/meiser79/intercom-satellite/releases/latest) and download `intercom-satellite-<version>.apk`.
2. Open the file and allow the browser or file manager to install apps when Android asks.
3. Later updates install over it and keep your settings, as long as they come from the same releases page (they are signed with the same key).

### First start

1. Open the app, tap **Settings** in the top bar and paste the **intercom key**.
2. Go back. The kiosks on the network show up as tiles by themselves.
3. Once the intercom runs, the app asks for three things. Allow them all for a phone that should ring reliably:
   - **Background reception** (unrestricted battery use), so calls arrive while the app is closed.
   - The **phone account**, so kiosk calls ring in Android's own phone app, headset buttons included.
   - **Calls on the lock screen**, so a ringing call shows over the lock screen.

   Anything you skip stays in **Settings** and can be turned on later.

<img src="https://raw.githubusercontent.com/meiser79/intercom-satellite/main/docs/screenshots/kiosks.png" width="250" alt="The kiosk list with four kiosks, one in Do not disturb">

> **Only if a kiosk is missing:** a kiosk in another VLAN, or on a network that blocks mDNS, does not show up by itself. Add it with **Add kiosk** and its address, for example `192.168.1.50` or `kitchen.local`. The default port is 2324; add another one after a colon. Start the address with `https://` when the kiosk encrypts its communications.

### Try it

1. Tap **Call** on a kiosk tile. Hold the talk button to speak, or tap the push-to-talk button below it to talk hands-free.
2. Call the phone from the kiosk: the phone shows up in the kiosk's intercom list under its name. The call rings in the phone app, or in Intercom Satellite if you skipped the phone account.
3. Tap **Video** on a kiosk with a camera to see who is there.

| Incoming call | In a call | Video call |
|---|---|---|
| <img src="https://raw.githubusercontent.com/meiser79/intercom-satellite/main/docs/screenshots/incoming-call.png" width="220" alt="An incoming call from the Hallway kiosk"> | <img src="https://raw.githubusercontent.com/meiser79/intercom-satellite/main/docs/screenshots/call.png" width="220" alt="A call with the Hold to talk button"> | <img src="https://raw.githubusercontent.com/meiser79/intercom-satellite/main/docs/screenshots/video-call.png" width="220" alt="A video call with the kitchen's picture and the phone's own camera in the corner"> |

Announcements, room groups, widgets, quiet hours and the other features are described in the app's [setup guide](https://github.com/meiser79/intercom-satellite/blob/main/docs/Setup.md).

## Part 2: The Intercom Gateway in Home Assistant

### Install

1. In Home Assistant, open **Settings → Apps → App store**, then the menu at the top right → **Repositories**.
2. Add `https://github.com/meiser79/intercom-gateway` and close the dialog.
3. Find **Intercom Gateway for Kiosk Satellite** in the store, install it and press **Start**. Leave **Start on boot** on.
4. Open **Intercom Gateway** in the sidebar.

The app uses the host network, because SIP, RTP and the kiosks' calls back need the real LAN address. It must not share these ports with anything else on the Home Assistant host:

| Port | Use |
|---|---|
| UDP 5070 | SIP (configurable) |
| UDP 10000–10100 | RTP audio (configurable) |
| TCP 2325, 2326 | calls back from the kiosks (plain, TLS) |
| TCP 2330–2349 | intercoms connected through the relay (configurable) |
| TCP 2350 and up | lines for calling out, two ports each |
| UDP 5353 | mDNS (optional) |

<!-- screenshot: the gateway's page right after the first start, Status and Intercom sections -->

### Set the intercom key

Under **Intercom**, paste the same key as on the kiosks and press **Save**. The field never shows the stored key again; leave it empty to keep it.

### Prepare the PBX

Each **bridge** of the gateway is one normal extension on your PBX. When that extension is called, the bridge's kiosks ring. In Asterisk (PJSIP), for example extension 2001:

```
[2001]
type=endpoint
context=from-internal
disallow=all
allow=g722,ulaw,alaw
direct_media=no
rtp_symmetric=yes
force_rport=yes
rewrite_contact=yes
auth=2001
aors=2001

[2001]
type=auth
auth_type=userpass
username=2001
password=SECRET

[2001]
type=aor
max_contacts=1
```

Allow **G.722** for wideband audio: the kiosks record and play at 16 kHz, as G.722 does. Without it the gateway falls back to G.711 at 8 kHz. In another SIP PBX, create an extension with the codecs G.722, ulaw and alaw and *Direct Media* off.

### Connect the gateway to the PBX

Under **SIP / Asterisk**:

- **PBX (host[:port])**: your PBX, for example `192.168.1.10:5060`.
- **Local IP**: leave empty; the gateway picks the address it reaches the PBX from. Set it only when Home Assistant has several networks.
- **SIP port**, **RTP from/to**, **Ring timeout**: keep the defaults unless something clashes.

### Add a bridge and its kiosks

1. Under **Bridges**, press **+ Bridge** and fill in the SIP account: **SIP user (ext.)** `2001`, the **Password**, and **Auth user** only if it differs from the extension.
2. Pick the **Mode**:
   - **Ring (first to answer wins)**: all kiosks of the bridge ring, the first to answer talks to the caller.
   - **Announce (one-way to all)**: the caller speaks to all kiosks at once, as an announcement.
3. Under **Kiosks on the network**, each kiosk found over mDNS has **+ Add to bridge…**: pick the bridge. The gateway calls a kiosk added this way at the address it announces, so it keeps working when its IP address changes.
4. Press **Save**. The **Status** at the top shows the bridge as **registered**.
5. Press **Test** next to a kiosk: it rings, and the log at the bottom shows the result.
6. Call extension 2001 from any phone on the PBX. The kiosks ring and show the caller's name and number.

> **Only if a kiosk is missing from the list:** mDNS does not cross routers, so a kiosk in another VLAN (without an mDNS reflector) stays invisible to the gateway. Add it with **+ Kiosk by hand**, host and port (default 2324). Such a kiosk is called at that fixed address, so give it a DHCP reservation.

You can add more bridges for more extensions, for example one per floor, or one in Ring mode and one in Announce mode for the same kiosks.

<!-- screenshot: a bridge with two kiosks, the Status showing it registered -->

### Calling out (optional)

Under **Calling out**, each **line** becomes an extra entry in the kiosks' intercom list, for example "Mama" with the number `600`. A kiosk that calls it reaches that number on the PBX, from the SIP account of the bridge you pick under **Call from the SIP account of**. The number has to be dialable from that extension's context. Up to 16 lines; each gets two ports of its own from 2350 on.

### Back up the configuration

**Export configuration** downloads `config.json`. With **Include intercom key and SIP passwords** ticked it is a full backup; keep that file private. **Import configuration** fills the form from such a file, and nothing changes until you press **Save**.

## Part 3: Calls away from home

With the gateway installed, Intercom Satellite also reaches the kiosks over mobile data or a foreign Wi-Fi, through your Home Assistant. Through it, the phone calls the kiosks and the kiosks and bridges call the phone, video included. No port is opened and no VPN is needed. At home the app reaches the kiosks directly and the relay pauses by itself.

### What you need

- Home Assistant reachable from outside over `https://`, with WebSockets. With Nabu Casa this works as it is and you can skip the next section.
- Without Nabu Casa, a reverse proxy in front of Home Assistant, usually NGINX, with longer timeouts as described next.

### Reverse proxy: raise the timeouts (not with Nabu Casa)

Between calls the connection from the phone to the gateway stays quiet for long stretches. NGINX closes a connection after 60 seconds without data, both reading and sending, so the relay drops about every minute and connects again. Raise both timeouts to 10 minutes:

```nginx
proxy_read_timeout 600s;
proxy_send_timeout 600s;
```

**With the NGINX app in Home Assistant** (*NGINX Home Assistant SSL proxy*, the official app from the Home Assistant app store, the usual choice for remote access with your own domain, e.g. together with *Duck DNS* or *Let's Encrypt*):

1. If it is not installed yet: **Settings → Apps → App store → NGINX Home Assistant SSL proxy → Install**, then set it up as its own documentation describes (domain, certificate, `trusted_proxies` in Home Assistant's `configuration.yaml`).
2. Create the folder **`/share/nginx_proxy/`** and in it the file **`nginx_proxy_default_relay.conf`** with the two lines above. The `share` folder is reachable over the *Samba share* app (network share `share`), the *Terminal & SSH* app (`/share`), or the *Studio Code Server* app.
3. In the NGINX app's **Configuration** tab, set `customize` → `active` to `true`, `default` to `nginx_proxy/nginx_proxy_default*.conf`, so the file is found in the new folder, and `servers` to `nginx_proxy/servers/*.conf`, so the file is not read a second time as an extra server:
   ```yaml
   customize:
     active: true
     default: nginx_proxy/nginx_proxy_default*.conf
     servers: nginx_proxy/servers/*.conf
   ```
4. **Save** and **Restart** the NGINX app, then check its **Log** for errors.

The app includes this file in the `server` block for your Home Assistant domain, so both timeouts apply to everything it proxies to Home Assistant, the gateway's relay included.

### Set it up

1. **Create a Home Assistant user for the phone** (optional, but tidy): **Settings → People → Users → Add user**. It does not need to be an administrator.
2. **Create a token:** sign in as that user, open **Profile → Security → Long-lived access tokens** and create one. Copy it now; Home Assistant shows it only once.
3. **In the app**, open **Settings → Calls away from home**, turn it on and enter:
   - **Home Assistant address**: the one you use from outside, for example `https://ha.example.org`.
   - **Token**: the token from step 2.
4. **Connect the phone to the home Wi-Fi once.** The gateway announces itself there and the app fills in the **App slug** by itself. If you set this up while away, copy the slug from the gateway's page under **Relay** (button **Copy**) and paste it into the app.

<!-- screenshot: the app's "Calls away from home" settings with the status line -->

### Check it

Turn Wi-Fi off on the phone. The status under the fields changes to **Connected: N kiosks, reachable at port P.** and the home screen shows *Via Home Assistant*. Call a kiosk, then call the phone from a kiosk.

On the gateway's page, the phone now shows under **Kiosks on the network** as *via relay*. Add it to a bridge like a kiosk, and calls to that extension ring the phone too, wherever it is.

A call carries on when the phone leaves the Wi-Fi: it shows *Reconnecting …* for a moment and comes back through Home Assistant. This needs Kiosk Satellite 2026.12.5 or later on the kiosk.

## Troubleshooting

| Symptom | Check |
|---|---|
| The app finds no kiosks | Same network, no client isolation; **Find other kiosks** on the kiosk; or add the kiosk by address. |
| A call fails with a key error | The intercom key is exactly the same on the kiosks, the phone and the gateway. |
| The bridge does not register | PBX address and port, SIP user and password, and that the gateway's SIP port (UDP 5070) is free on the Home Assistant host. |
| The kiosks ring, but there is no audio | `direct_media=no` and `rtp_symmetric=yes` on the extension; the RTP ports (UDP 10000–10100) are free. |
| Narrowband audio | G.722 is not allowed for the extension. |
| Calls do not ring while the phone is locked | **Background reception** and **Calls on the lock screen** in the app's **Settings**; some manufacturers limit background apps on top. |
| *Home Assistant rejected the token.* | The token, and that its user still exists. |
| *The gateway app is not known yet.* | Connect to the home Wi-Fi once, or paste the slug. |
| *The gateway app was not found.* | The slug, and that the gateway is installed and started. |
| *The gateway refused the phone: the intercom key differs.* | Same key in the app and the gateway. |
| The relay connects, but drops every minute | `proxy_read_timeout` and `proxy_send_timeout` in your reverse proxy, see [Reverse proxy: raise the timeouts](#reverse-proxy-raise-the-timeouts-not-with-nabu-casa). |

## More

- The gateway's [user guide](../DOCS.md), also shown in Home Assistant under the app's **Documentation** tab.
- How the relay works: [docs/Relay.md](Relay.md).
- Intercom Satellite's [setup guide](https://github.com/meiser79/intercom-satellite/blob/main/docs/Setup.md).
