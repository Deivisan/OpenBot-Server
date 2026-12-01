# Security

## What this software can do

The host runs on your phone with the access **you** grant it. With root it can drive the whole
device (launch apps, send input, capture the screen, read files). Treat it like a shell account
on your phone.

## Reporting a vulnerability

Open a **private** security advisory: <https://github.com/Deivisan/openbot-android-server/security/advisories/new>

Please do not open a public issue for: command injection through the control socket, escape
from the module's state dir, privilege escalation beyond the granted level, or secrets leaking
through logs/panel.

Include: version, Android version, root manager, the exact command or request, and what you
expected vs. what happened. You get an acknowledgement within a few days; fixes land in the next
release with credit unless you prefer otherwise.

## Hardening tips

- Prefer the **controlled** level (ADB/bridge) or a **root allow-list** instead of full root.
- Keep `manual-stop` for when you want the host truly off — the watchdog respects it.
- The control socket is a unix socket with `0700` on its directory; do not expose it to the
  network without your own auth layer.
