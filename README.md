# Sync State

A [Silo](https://siloserver.org) plugin that keeps each person's **watched**, **unwatched** and **resume points** in sync between Silo, Plex, Jellyfin and Emby. Everything is set up from the plugin's settings page.

## Before you start

> [!IMPORTANT]
> - Run Silo's **History Import** (Admin › Users) for each person, so past plays keep their real dates.
> - Turn off Silo's **Webhook Sync** and any **Plex watch provider**, so plays aren't imported twice.

## Install

Download the binary for the machine Silo runs on from the [latest release](https://github.com/sweatyeggs69/Sync-State/releases/latest), then upload it on Silo's admin plugin page.

| Binary | For |
| --- | --- |
| `plugin-linux-amd64` | Most Docker, Unraid and x86 servers |
| `plugin-linux-arm64` | Raspberry Pi and other ARM machines |
| `plugin-darwin-arm64` | Apple Silicon Macs |
| `plugin-freebsd-amd64` / `-arm64` | FreeBSD and TrueNAS CORE |

Each release includes `checksums.txt` and a signed build provenance record:

```sh
gh attestation verify plugin-linux-amd64 --repo sweatyeggs69/Sync-State
```

## Setup

1. **Silo admin API key.** An **unscoped** key on the **Owner** account ([how to create one](https://siloserver.org/docs/api-keys)). Silo gives plugins no other way to read or change watch history. Sync State uses it to list users, read the catalog, and create one limited key per person (`catalog:read`, `watch:read`, `watch:write`).
2. **Plex.** Server URL and the owner's [X-Plex-Token](https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/).
3. **Jellyfin / Emby.** Server URL and an API key from **Dashboard › API Keys**.
4. **People.** One line per Silo profile. A server left off a line is skipped for that person; an unlisted profile isn't synced.

   ```
   kyle = plex:kyle, jellyfin:kyle, emby:kyle
   kyle › Kids = plex:Kids
   pam = jellyfin:pam
   ```

5. **First sync.** *Merge* (default) marks anything watched anywhere as watched everywhere. Picking a server instead makes everything match it, unwatches included.
6. **Sync resume points** is on by default; turn it off to sync only watched and unwatched.
7. Press **Check connection**. Any line that doesn't match is listed with the exact names to use.

Sync runs every 5 minutes. Change the interval or run it now under **Scheduled Tasks**.

## How it works

Each run, for each person:

1. **Read** watched and in-progress movies and episodes from Silo and each enabled server.
2. **Match** titles across servers by IMDb, TMDB or TVDB ID (episodes by show, season and episode). When IDs don't agree, it falls back to the file and folder names, ignoring mount points, case and extension. This covers home videos and episodes numbered differently between servers.
3. **Compare** with the state saved last run to find what changed.
4. **Apply** each change to every other server. If two servers changed the same title, the newest change wins.
5. **Save** the new state, so the plugin's own writes never echo back.

A title missing from one server still syncs between the others, and is retried each run in case it's added later.

## Known limits

- **Silo and Plex can't backdate plays.** A copied play gets the sync time; Jellyfin and Emby keep the original date. That's why History Import comes first.
- **Unwatches have no timestamp,** so they're dated when detected.
- **Music, photos and audiobooks are ignored.**
- **One server of each type** can be configured.
- **Plex Home users with a PIN can't be synced.** Share the server with them instead.
- **Every run reads each person's full history.** Fine for home libraries; lengthen the interval if it's slow.

## Privacy and network access

- **Silo:** its own `/api/v2` on loopback. Per-person keys show under **API Keys** as *Sync State*.
- **Plex:** your server, plus `plex.tv` to find the server's users and their tokens. Each person is read and written with their own token.
- **Jellyfin / Emby:** your server only.
- Redirects are refused, so tokens never go anywhere else.
- Sync state and keys are kept in Silo's encrypted plugin storage. Nothing is sent to third parties.

## Development

```sh
make test       # tests with fake Silo, Plex and Jellyfin servers
make vet
make build      # ./plugin manifest prints what Silo sees
make build-all  # every platform into dist/
```

To release, set `version` in `manifest.json`, merge to `main`, then push a matching tag (e.g. `git tag v0.4.2 && git push origin v0.4.2`). The Release workflow tests, builds, signs and publishes it. Tags with a suffix like `-beta.1` become prereleases.

## Support

Open a [GitHub issue](https://github.com/sweatyeggs69/Sync-State/issues).

## License

[MIT](LICENSE)
