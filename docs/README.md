# Music Shelf documentation

Start with the [quick start](../README.md#quick-start) or follow the [deployment guide](deployment.md) for permissions, reverse proxy settings and backups.

## Use Shelf

| Task | Guide |
| --- | --- |
| Upload albums, edit tags and covers, check albums or undo changes | [Library](tags.md) |
| Create, import and edit Navidrome playlists | [Smart playlists](smart-playlists.md) |
| Set up accounts and passkeys | [Accounts](auth.md) |
| Connect an agent and review its proposals | [Agents and Inbox](agents.md) |
| Configure downloads or import download history | [Qobuz](sources/qobuz.md) and [Apple Music](sources/apple-music.md) |
| Search and download through the bot | [Telegram](telegram.md) |
| Find out where a download came from | [Provenance files](provenance.md) |
| Check format limits and dependency constraints | [Known issues](issues.md) |

## Develop and test Shelf

- [Architecture](architecture.md) covers modules, events, the [HTTP API](architecture.md#http-api) and [configuration](architecture.md#configuration).
- [Data model](data-model.md) describes the SQLite tables and their migrations.
- [Decisions](decisions.md) explains the design choices behind the code.
- [UI design](ui/design/README.md) lists the screens and layout rules.
- [Manual checklist](manual-checklist.md) covers checks that need a live deployment.
