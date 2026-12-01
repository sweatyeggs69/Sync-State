# Sync State

A Silo plugin that keeps each person's **watched**, **unwatched** and **resume points** in step between Silo and Plex, Jellyfin and Emby, all at once. Everything is set up on the plugin's stock settings page in Silo, with no per-profile steps.

## How it works

A scheduled task runs every 5 minutes (change it under **Scheduled Tasks**). For each person:

1. **Read** what they've watched and partly watched on Silo and on each enabled server.
2. **Match** the same title across servers:
   - Movies: by IMDb, TMDB or TVDB ID.
   - Episodes: by the show's IDs plus season and episode.
   - **File name fallback:** when IDs don't match, titles match by the end of the file path (folder and file name; for episodes, show and season folders too), ignoring case and extension, so different mount points don't matter. Two titles are never joined this way if their IDs say they're different movies or shows. This covers home videos with no IDs, and episodes numbered differently on each server, such as anime on TVDB vs TMDB.
3. **Compare** each server with the state saved after the last run, to find what changed there: watched, unwatched or resume point moved.
4. **Apply** each change to every other server. If two servers changed the same title, the newest change wins.
5. **Save** the state after the writes, so the plugin's own changes never echo back.

The saved state lives in Silo's encrypted plugin storage.

**First sync** is chosen in settings:

- **Merge** (default): anything watched anywhere becomes watched everywhere. Nothing is unwatched.
- **A source server:** everything is made to match that server, unwatches included.

## Install

1. Download the binary for the machine Silo runs on from the [latest release](https://github.com/sweatyeggs69/Sync-State/releases/latest):
   - `plugin-linux-amd64` for most Docker, Unraid and x86 servers;
   - `plugin-linux-arm64` for a Raspberry Pi or other ARM machine;
   - `plugin-darwin-arm64` for Apple Silicon.
2. In Silo, upload it on the admin plugin page.

Each release includes `checksums.txt`. Every binary also carries a signed build provenance record, which you can check with:

```sh
gh attestation verify plugin-linux-amd64 --repo sweatyeggs69/Sync-State
```

## Setup (plugin settings page)

0. **Before you start:** run Silo's **History Import** for each person, so past plays keep their real dates. The settings form's header reminds you.
1. **Silo admin API key:** an **unscoped** key on the **Owner** account ([how to create one](https://siloserver.org/docs/api-keys)). Silo gives plugins no other way to see or change watch history. It's used for:
   - listing users and profiles (`admin:users`);
   - reading the catalog with file paths (`admin:catalog:paths`);
   - creating one limited key per mapped person, with only `catalog:read`, `watch:read` and `watch:write`.

   It must be unscoped, because scoped keys can't create keys.
2. **Plex:** server URL and the owner's X-Plex-Token ([how to find it](https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/)).
3. **Jellyfin / Emby:** server URL and an API key from that server's **Dashboard › API Keys**.
4. **People:** one line per Silo profile.

   ```
   kyle = plex:kyle, jellyfin:kyle, emby:kyle
   kyle › Kids = plex:Kids
   pam = jellyfin:pam
   ```

   - A server left off a line is skipped for that person.
   - A profile not listed isn't synced.
5. Press **Check connection**. Any line that doesn't match gets listed with the exact names to use.

The setup links open in a new tab from the plugin's setup instructions. Silo shows field descriptions as plain text, so links can only go in the setup instructions.

## How it reaches each server

- **Silo:** through `/api/v2` on loopback.
  - Silo doesn't let API keys impersonate, so the admin key creates one narrow key per mapped account. That key can only read the catalog and read and change that account's watch state.
  - These keys show in **API Keys** as *Sync State*, and their creation is audited.
- **Plex:** the owner token finds every user on the server, then gets each one's own server token. Each person's reads and writes use their own token. Plex Home users with a PIN can't be synced; share the server with them instead.
- **Jellyfin / Emby:** the admin API key acts for each user.

## Titles a server doesn't have

- **Music, photos and audiobooks are ignored.** Only movies and TV episodes are read, on every server.
- **A movie or episode one server doesn't have** (e.g. a Plex-only library) still syncs between the servers that do. The missing server is counted as "not in a library", not treated as an error.
- **The change stays pending and is retried each run.** If that server adds the title later, it picks up the watched state then, unless a newer change somewhere has replaced it.

## Known limits

- **Silo and Plex can't backdate a play,** so a play copied to them is stamped with the sync time. Jellyfin and Emby keep the original date. That's why History Import comes first.
- **Unwatches have no timestamp anywhere,** so one is dated when it's detected.
- **Every run reads each person's full watched list on every server,** which is how unwatches are found. That's fine for home libraries; lengthen the interval if it's slow.
- **Only one server of each type** can be configured.
- **Turn off Silo's Webhook Sync and any Plex watch-provider connections,** so plays aren't imported twice.

## Releasing

1. Set `version` in `manifest.json` (e.g. `0.3.11`) and merge it to `main`.
2. Tag that commit and push the tag:

   ```sh
   git tag v0.3.11
   git push origin v0.3.11
   ```

The **Release** workflow:
- checks that the tag matches `manifest.json` and is on `main`;
- runs the tests;
- builds every platform the manifest lists;
- writes `checksums.txt` and a provenance attestation;
- publishes the GitHub release with generated notes.

A tag with a suffix, such as `v0.4.0-beta.1`, is published as a prerelease.

## Development

```sh
make test       # engine tests plus fake Silo, Plex and Jellyfin servers
make vet
make build      # ./plugin manifest prints what Silo sees
make build-all  # dist/ for every platform
```

## Network access and data

- **Silo:** Silo's own `/api/v2` on the loopback address the plugin host reports. It uses the admin key and the per-person keys it creates.
- **Plex:** the configured server URL, plus `plex.tv`:
  - `/api/v2/user` and `/api/servers/<id>/shared_servers` to find the server's users and their tokens;
  - `/api/home/users` and, for Plex Home users, `/api/home/users/<id>/switch` and `/api/v2/resources`.
- **Jellyfin / Emby:** the configured server URL only.
- **Redirects are refused,** so tokens are never sent to another address.
- **Stored data:** in Silo's encrypted plugin state, not on disk. That's each person's last-synced watch state (title IDs, file names, server item IDs) and the per-person Silo keys. Nothing is sent anywhere else.

## Support

Report problems and questions in [GitHub Issues](https://github.com/sweatyeggs69/Sync-State/issues). Maintainer: @sweatyeggs69 (see `CODEOWNERS`).

## License

[MIT](LICENSE)
