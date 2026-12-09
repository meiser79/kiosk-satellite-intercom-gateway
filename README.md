# Intercom Gateway for Kiosk Satellite (`intercom-gateway`)

Project page: <https://github.com/meiser79/intercom-gateway>

Gateway **SIP → Kiosk Satellite Intercom**. An Asterisk account becomes an extension; when someone calls it, one or more kiosks ring. Whoever answers first talks to the caller.

```
Asterisk ── SIP/RTP (G.722 or G.711) ──▶ Gateway ── HTTP + WebSocket (PCM16 16 kHz) ──▶ Kiosk(s)
```

## Features
- One SIP account per **bridge** (registration with digest auth) and **several kiosks** per bridge.
- *Ring* mode: all kiosks ring, the first to answer wins, the others are cancelled.
- The kiosk shows the **SIP caller** as the caller: "Name (number)" from the caller's display name and number; for trunk calls `P-Asserted-Identity` is preferred. The name appears on the ring screen, in the log, in missed calls and in the intercom sensor.
- *Announce* mode: one-way audio to all kiosks of the bridge (the kiosk's "announcements" feature).
- Kiosks are found over mDNS (`_kiosk-satellite._tcp`) and assigned to a bridge from the list; a kiosk added that way is called at the address it announces now, so a new DHCP lease does not break it. Kiosks in other networks can still be entered by hand.
- Configuration page: intercom key (input only, never sent back), PBX, kiosks on the network, bridges, a "Test" button per kiosk, status and log.
- **Relay for calls away from home:** the [Intercom Satellite](https://github.com/meiser79/intercom-satellite) app for Android and the [Intercom Satellite Desktop App](https://github.com/meiser79/intercom-satellite-desktop) for Linux connect through Home Assistant (ingress, long-lived token) and then call the kiosks, and are called by them and by the bridges, over mobile data or any other network. No open port and no VPN; the gateway stands in for the intercom on the LAN. Setup in [DOCS.md](DOCS.md), design in [docs/Relay.md](docs/Relay.md).
- **Getting started:** [docs/Onboarding.md](docs/Onboarding.md) walks through the app, the gateway and calls away from home, step by step.
- **Calling out:** lines, extra kiosks the kiosks and intercoms can call, at home and through the relay; the gateway puts each call through to the line's number on the PBX, from a bridge's SIP account.
- A Home Assistant app: the page opens through ingress, only HA administrators can change the settings, the configuration lives in `app_config`.

## Not included
- Dialing any number from a kiosk: a kiosk calls only the numbers set up as lines
- SIP over TCP or TLS
- An INVITE without SDP (late offer): it is refused with 488
- SRTP
- IPv6 on the SIP side
- Codecs other than G.722, PCMU and PCMA, e.g. Opus or G.729
- DTMF
- Video

## Layout
```
src/main.go          daemon entry point: listeners, wiring
src/gateway/         configuration store, SIP user agent, intercom client, call logic, mDNS discovery, web UI
src/audio/           G.722, G.711 and 8 kHz <-> 16 kHz conversion
tests/               black-box tests: fake PBX and fake kiosk, fake intercom for the relay, protocol vectors
docs/Relay.md        how the relay for intercoms away from home works
docs/Onboarding.md   step-by-step guide: the app, the gateway, calls away from home
DOCS.md              user guide, shown in Home Assistant
config.yaml          Home Assistant app manifest (the Dockerfile builds ./src)
repository.yaml      Home Assistant repository descriptor (this repo is a single-app repository)
```

## Installation

**Home Assistant (repository):** add <https://github.com/meiser79/intercom-gateway> under *Settings → Apps → App store → Repositories*, then install *Intercom Gateway for Kiosk Satellite*.

**Home Assistant (local):** create the folder `/addons/intercom_gateway/` (Samba/SSH), copy the contents of this repository into it, refresh *Local apps* in the app store, install, start.

## Asterisk (PJSIP)
A normal extension, for example:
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
In another SIP PBX: create an extension, codecs g722, ulaw and alaw, *Direct Media* off.

The gateway takes media only from the address in Asterisk's SDP (with `direct_media=no`, Asterisk's own), the port from the first packet from there.

## Tests
```
go test -race ./tests/
```
The tests start a simulated PBX (REGISTER with digest, INVITE, RTP, BYE) and simulated kiosks (answer, decline, do not disturb, wrong key) and check the full audio path in both directions. The fake PBX and fake kiosk bring their own SIP, digest and token code, so they do not share bugs with the gateway. `tests/token_test.go` pins the token format with a vector computed in Python; `tests/testdata/` holds G.722 vectors made with ffmpeg, which the codec matches bit for bit both ways. The relay tests connect a fake intercom to the tunnel and check streams both ways, the allowed targets, the port range, the intercoms' mDNS announcements and resuming a broken tunnel.

## Protocol
The gateway reimplements Kiosk Satellite's intercom protocol (it does not copy its code): HMAC-SHA256 token (`"intercom:"+KEY`, 60 s, single use), `GET /api/intercom/identity`, `POST /api/intercom/call`, signals `POST /api/intercom/call/<id>`, audio over WebSocket in 80 ms PCM16 frames. The key is a signing secret, not an encryption key; encryption is the kiosks' TLS setting (neither side checks certificates).

The relay adds a WebSocket at `/relay/tunnel` behind ingress that carries the intercom's TCP connections as frames, and mDNS announcements of the gateway (`_intercom-gw._tcp`, with its app slug) and of each intercom in the tunnel; see [docs/Relay.md](docs/Relay.md).

## License
Copyright 2026 Peter Meiser

Licensed under the [Apache License, Version 2.0](LICENSE).
