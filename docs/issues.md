# Known issues and limitations

Open bugs, upstream limits, and dependency constraints.

## Format limitations

- **M4A lowercase Picard atoms are read-only.** `go-taglib` cannot change or remove `----:com.apple.iTunes:originaldate` or `originalyear`, and nothing reads the uppercase atoms it adds instead.
- **WMA limits.** WMA refuses custom fields, multi-value writes, keys TagLib has no WMA attribute for such as `COMPILATION`, and files with two pictures, because TagLib reorders them on save and fails read-back.

## Source and Navidrome limitations

- **Apple Music videos and stations.** Music video and station links are not supported. When an album or playlist includes music videos, `amdl` still saves them as `.mp4` files, which Shelf ignores.
- **Apple Music `wrapper-lite`.** Runs on `amd64` only, requires a privileged container, enforces a 60-second 2FA code window, handles `/key` and `/m3u8` one request at a time, and queries hardcoded DNS servers `223.5.5.5` and `223.6.6.6`.
- **Navidrome quick-scan quirks.** Navidrome keeps an album's old `songCount` after a quick scan removes a track, although `getAlbum` returns the real track list. It also serves a placeholder cover for a few seconds after a scan before serving a new cover.

## Dependency constraints

- **TypeScript pinned at `6.0.3`.** `vue-tsc` `3.4.4` cannot start with TypeScript 7, which dropped `lib/tsc`. TypeScript 7.1 is stable, so move once `@vue/content-mapper` 4 is stable, then put `vueCompilerOptions` under `contentMappers[].options` in `tsconfig` and declare global components in `GlobalComponents`.
- **`jsdom` pinned at `31.2.0`.** `vitest` `5.1.2` reads jsdom `Blob` bytes through `jsdom/lib/generated/idl/utils.js`, which `jsdom` `31.3.0` replaced with `webidl2js-api.js` via `webidl2js` 22, breaking `URL.createObjectURL` on `File` in tests. Unpin once Vitest resolves `webidl2js-api.js`.
- **`web/package.json` overrides.** Keep the `overrides` for `glob >= 14.0.7` under `js-beautify` and `minimatch >= 11.0.10` under `editorconfig` until `js-beautify` depends on fixed versions.
