# loupe

[loupe](https://github.com/bmcreations/loupe) streams Android and iOS devices
to a browser and lets agents drive them. When it runs on the same Mac, slipway
works with it two ways: the Builds page opens from loupe, and a build can be
installed on a device loupe drives.

## The Builds page in loupe

At startup and every 30 seconds after, slipway registers itself as a loupe
extension:

```http
POST https://localhost:18456/api/extensions
Authorization: Bearer <loupe token>

{"name": "slipway", "url": "http://127.0.0.1:18470", "label": "Builds", "page": "/"}
```

loupe keeps a registration for 90 seconds, so the repeat keeps it listed, and
slipway takes it back with `DELETE /api/extensions?name=slipway` when it shuts
down. Registration failures are logged once each time the outcome changes, not
every 30 seconds. `-loupe ""` turns registration off.

loupe then proxies `https://<loupe>/api/ext/slipway/...` to slipway's API
listener, behind loupe's own token, and strips loupe's cookie and token before
forwarding. A loupe build that knows the `page` field lists **Builds** in its
drawer and opens the page inside loupe. An older loupe ignores the field; the
page still works at `https://<loupe>/api/ext/slipway/`.

The page uses only relative URLs, so it works under that prefix and at
`http://127.0.0.1:18470/` alike.

Install links don't go through loupe. iOS's installer sends no cookie and no
token, so loupe would refuse it; links point at slipway's own install
listener.

## Installing on a device

slipway has no route that installs on a device. That would mean slipway
holding loupe's token and lending it to anyone who can reach slipway's API.
Instead the caller installs with its own loupe access:

```sh
slipway build ios -o /tmp/example.ipa
curl -k -X POST -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/claims?target=ios:$UDID"
curl -k --data-binary @/tmp/example.ipa \
  -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/install?target=ios:$UDID&launch=1"
curl -k -X DELETE -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/claims?target=ios:$UDID"
```

`-k` skips the certificate check, which loupe's own clients also skip on
loopback: its certificate names the tailnet host or is self-signed.

A `slipway build ios` IPA is built for devices (`generic/platform=iOS`), so it
installs on an iPhone but not on a simulator. The
[`/install` skill](skill.md) does these steps for a Claude Code session.
