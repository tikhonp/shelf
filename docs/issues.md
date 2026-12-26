# Known issues

## Tag formats

- In M4A files, `go-taglib` cannot change or remove Picard's lowercase `----:com.apple.iTunes:originaldate` and `originalyear` atoms. The uppercase versions it writes have no effect.
- WMA files cannot accept custom fields, multiple values or keys without a TagLib attribute, such as `COMPILATION`. Shelf also rejects writes to WMA files with two pictures because TagLib reorders them on save.

## Apple Music

Shelf rejects links to music videos and stations. When an album or playlist includes music videos, `amdl` downloads them as `.mp4` files. Shelf ignores those files.

The [wrapper](sources/apple-music.md) requires a privileged `amd64` container. It allows 60 seconds for the two-factor code and handles one `/key` or `/m3u8` request at a time. It uses the DNS servers `223.5.5.5` and `223.6.6.6`.

## Navidrome scans

After a quick scan removes a track, `songCount` can still include it. Use the track list in `getAlbum` to check the count. Navidrome can also show a placeholder for a few seconds after a cover change.

## Web dependencies

[The web package manifest](../web/package.json) limits several dependencies.

- `vue-tsc` uses `lib/tsc`, which TypeScript 7 removed. Shelf uses TypeScript 6.
- Vitest reads `Blob` data through a private jsdom module that moved in jsdom 31.3. Shelf uses jsdom 31.2 so `URL.createObjectURL` works with `File` in tests.
- The `glob` and `minimatch` overrides keep `js-beautify` and `editorconfig` on patched dependencies.
