# Design

Use the [app styles](../../../web/src/styles) for changes to the interface. The [screens](screens) show sample data at fixed sizes. Open a screen in a browser and add `?theme=day` for the Day theme.

## Screen files

- [tokens.css](tokens.css) defines the colors, fonts and side gutter.
- [components.css](components.css) styles shared controls. [library.css](library.css) adds Library layouts.
- [slide.css](slide.css), [gear.css](gear.css) and [tips.css](tips.css) style passkeys, switches and Inbox notes.
- The [playlist editor](../../../web/src/pages/PlaylistsPage.vue) and its [styles](../../../web/src/styles/playlists.css) show the current desktop and phone layouts.

### Phone screens, 390 by 844

| Screen | Shows | Route |
| --- | --- | --- |
| `MS-phone-start` | Search before the first search: the field, the Sources cap, the type knob and the running download | `/search` |
| `MS-phone-search` | Album results from both sources, one album just queued, and the Queued slot above the tab bar | `/search` |
| `MS-phone-search-tracks`, `-artists`, `-playlists` | The other result types | `/search` |
| `MS-phone-search-day` | Album results in the Day theme | `/search` |
| `MS-phone-album` | An album and its tracks | `/search` |
| `MS-phone-album-format` | The album with the format menu open | `/search` |
| `MS-phone-artist` | An artist with the Download all confirm open | `/search` |
| `MS-phone-playlist` | A playlist and its tracks | `/search` |
| `MS-phone-link` | A pasted Apple Music link | `/search` |
| `MS-phone-first-run` | No source ready yet | `/search` |
| `MS-phone-downloads` | The running download, the queue and the history | `/downloads` |
| `MS-phone-downloads-empty` | Nothing downloading, and the history | `/downloads` |
| `MS-phone-download` | One download, live, with its tracks | `/downloads/:id` |
| `MS-phone-status` | Every part's state, with Apple Music signed out | `/status` |
| `MS-phone-signin`, `-signin-code`, `-signin-done` | Apple Music sign-in: the Apple ID, the code, done | `/status` |

### Desktop screens, 1440 wide

| Screen | Shows | Route |
| --- | --- | --- |
| `MS-desk-search` | Results beside the current download and the queue | `/search` |
| `MS-desk-search-day` | The same in the Day theme, with the source switches open | `/search` |
| `MS-desk-album`, `-artist`, `-playlist` | A panel open beside the results; the artist has the Download all confirm open | `/search` |
| `MS-desk-link` | A pasted Apple Music link in place of the results | `/search` |
| `MS-desk-downloads` | Current download, queue and history, with one download open | `/downloads/:id` |
| `MS-desk-status` | Status with the sign-in dialog at the code step | `/status` |
| `MS-desk-settings` | Status with every part working, and the Notices and Density switches | `/status` |
| `MS-desk-search-compact`, `MS-desk-downloads-compact` | Search and Downloads with compact rows | `/search`, `/downloads/:id` |

### Library on the phone, 390 by 844

| Screen | Shows | Route |
| --- | --- | --- |
| [Playlist editor](#smart-playlists) on a phone | Playlist files, a focused group and a rule expanded for editing | `/library/playlists/:id` |
| `MS-phone-library` | The album list | `/library` |
| `MS-phone-library-filter` | The list with the filter menu open | `/library` |
| `MS-phone-library-album` | An album at All tracks, with its fields and tracks | `/library/:id` |
| `MS-phone-library-field` | One field's page, with its suggestions | `/library/:id` |
| `MS-phone-library-issues` | An album's issues | `/library/:id` |
| `MS-phone-library-staged` | Staged changes, with the Save bar in its slot | `/library/:id` |
| `MS-phone-library-ask` | A selected track, with the split warning in a slot | `/library/:id` |
| `MS-phone-library-day` | An album in the Day theme, with the player | `/library/:id` |
| `MS-phone-library-note`, `-issue-note` | A field's note and an issue's note, in a slot | `/library/:id` |
| `MS-phone-library-guide` | The Tagging guide | `/library/:id` |

### Library on the desktop, 1440 wide

| Screen | Shows | Route |
| --- | --- | --- |
| [Playlist editor](#smart-playlists) | File list beside the editor with rules and .nsp preview | `/library/playlists`, `/library/playlists/new`, `/library/playlists/:id` |
| `MS-desk-library` | The list, the Editor and the track list at All tracks | `/library/:id` |
| `MS-desk-library-list` | The wide list with no album open. The app adds a Source column after Quality, and `/` opens this tab. | `/library` |
| `MS-desk-library-all` | All fields | `/library/:id` |
| `MS-desk-library-track` | A selected track, playing, with two Genre values | `/library/:id` |
| `MS-desk-library-day` | Staged changes in the Day theme | `/library/:id` |
| `MS-desk-library-long` | Lyrics in the long-form editor | `/library/:id` |
| `MS-desk-library-cover` | The cover dialog | `/library/:id` |
| `MS-desk-library-ask` | The split warning | `/library/:id` |
| `MS-desk-library-note` | A hover note on a field name | `/library/:id` |
| `MS-desk-library-guide`, `-keys` | The Help sheet at Tagging guide and at Keyboard | `/library/:id` |
| `MS-desk-library-history` | History with one Save open | `/library` |
| `MS-desk-library-bulk`, `-run` | The bulk preview and a run in progress | `/library` |

### Other pages

| Page | Shows |
| --- | --- |
| `MS-states` | Search states, source errors, the rate-limit wait, Download all and sign-in results, at phone width |
| `MS-parts` | Every part and the main tokens |
| `MS-library-states`, `-states-day` | Every Library state, at phone width, in Night and Day |
| `MS-library-parts` | The Library parts, the fourth tab, and the changes to Status and Downloads |

### Account sign-in and agent review

These screens cover account sign-in and agent review. [auth.md](../../auth.md) and [agents.md](../../agents.md) describe their behavior.

| Screen | Shows | Route |
| --- | --- | --- |
| `MS-desk-account-signin` | Account sign-in, only the unit, with the Passkey slide and the key switch | any, while signed out |
| `MS-phone-account-signin` | Account sign-in on the phone, centered | any, while signed out |
| `MS-desk-account-setup`, `MS-phone-account-setup` | Create the first account | any, with no accounts |
| `MS-account-signin-states` | Eleven states, among them checking, the failures, session ended, no accounts and the phone with the keyboard open | any, while signed out |
| `MS-desk-status-account`, `MS-phone-status-account` | Account with the sign-out key switch, Passkeys and Password | `/status` |
| `MS-desk-status-agents`, `MS-phone-status-agents` | Agents, connections with their jacks, and Connect with a new prompt | `/status` |
| `MS-desk-inbox` | The Inbox list and a proposal under review, with the divider, rockers, the patch cable and the Accept bar. `#note` opens a note | `/inbox/:id` |
| `MS-phone-inbox` | The Inbox list on the phone | `/inbox` |
| `MS-phone-inbox-review` | A proposal on the phone. `#note` opens the `?` cap's note | `/inbox/:id` |
| `MS-desk-library-proposal` | The Library editor with an agent's values as suggestions | `/library/:id` |
| `MS-phone-library-inbox` | The phone Library with the Inbox cap and four tabs | `/library` |

On phones, the connection cards and the Connect form on Status expand and shrink to fit their contents.

[slide-demo.js](slide-demo.js) and [tips.js](tips.js) handle the passkey slide, key switch and notes in these screens.

### Album History

These screens cover album history. [tags.md](../../tags.md#the-editor) describes the behavior.

| Screen | Shows | Route |
| --- | --- | --- |
| `MS-desk-library-history-cap` | The Editor with the History cap | `/library/:id` |
| `MS-desk-library-album-history`, `-compact`, `-day` | Album History with one Save open, in Compact rows and in Day | `/library/:id` |
| `MS-phone-library-history-cap` | The phone album page with the History cap | `/library/:id` |
| `MS-phone-library-history`, `-open`, `-run` | The album's History, a Save open, and a run open | `/library/:id` |
| `MS-library-history-states` | Eight album History states at phone width | `/library/:id` |

To change an Album History screen, edit its [source board](boards/album-history). Install the web dependencies and run the export at the repository root.

```sh
NODE_PATH=web/node_modules node scripts/export-album-history.js docs/ui/design/boards/album-history docs/ui/design/screens
```

## Direction

The interface uses blue-grey panels, ivory buttons, red and blue knobs, lamps and wooden side rails. Use the [project glossary](../../../AGENTS.md#glossary) for on-screen text.

- The phone comes first for search and download. The desktop uses the same parts with more room.
- Night is the default theme. Day is a switch, and the app keeps the choice in `localStorage`.
- Each element shows one thing. A compact view of a download shows the cover, a display with tracks done and the current track, and one lamp per track. Only the detail view adds a picture, the disc being cut.
- Notifications never cover content. On the phone a notification such as Queued takes its own slot between the window and the tab bar, and the window gets shorter. On the desktop a result or a refusal takes the top of the side column, and Queued shows only in the row and the queue.
- Search covers every source by default and puts the results in one list, with the source named in plain text on each row.

## Root classes

The app's root element carries `rs` and these classes:

| Class | Effect |
| --- | --- |
| `day` | Switches to the Day theme. Without it the page is Night. |
| `ph` | Phone layout: taller title bars, 46px buttons, 56px menu rows. |
| `desk` | The brushed console background. Both layouts use it. |
| `console` | Desktop only. Adds the wooden sides and widens the side gutter from 24px to 38px. |
| `compact` | Desktop only. The Compact density: 40px rows instead of 58px, 36px track rows instead of 44px, and 30px covers instead of 46px. Without it the rows are Comfortable. |

The sample screens use `ph` for phones. The app switches to the phone layout below 720px. At narrow desktop widths the menu hides secondary items and lists drop columns.

## Layout

On a phone, `.stack` holds the panels above the tab bar. Notifications and confirmations take a slot and reduce the height available to the main panel.

[Shell](../../../web/src/components/Shell.vue) always shows Library and Status. Downloads add Search and Downloads. Agents add an Inbox tab on desktop. On a phone, open the Inbox through Library.

On the desktop, the menubar stays fixed at the top and every page fits the viewport height (`100dvh`) so scrolling stays inside each window or panel rather than the whole page. Below the menubar, the results window and a side column share the row and wrap below 1100px with internal scrollbars inside the console rails. A pasted link replaces the results with that item and keeps the current download beside it. The menubar and the content line up on one side gutter.

## Type

| Use | Font | Size |
| --- | --- | --- |
| Body | IBM Plex Sans | 14px, line height 1.45 |
| Secondary lines | IBM Plex Sans | 13px |
| Row titles | IBM Plex Sans, weight 600 | 15px |
| Search field and phone inputs | IBM Plex Sans | 16px |
| Buttons, tabs, headers, labels | IBM Plex Sans Condensed, weight 600 or 700, capitals, letter spacing .06em to .14em | 12px to 16px |
| Displays | Pixelify Sans | 15px lines, 26px to 36px readouts |
| Download log | IBM Plex Mono | 12.5px |

All four fonts are under the SIL Open Font License. The screens load them from Google Fonts. The app serves its own copies from `web/public/fonts`.

## Scales

- Spacing: 2, 4, 6, 8, 10, 12, 14, 16 and 20px. Windows have 14px of padding. Desktop windows sit 20px apart, phone modules 10px.
- Radii: 3px for buttons, 4px or 5px for displays and menubar tabs, 6px for fields and panels, 7px for windows, 12px for the tab bar. Lamps, knobs and artist pictures are round.
- Light falls from the top left. Top and left edges carry a highlight, and shadows fall down and to the right. A window's shadow is `4px 8px 22px rgba(0, 0, 0, .45)`. A pressed button sinks 2px.
- Touch targets on the phone are 44px or more. A title-bar cap is 30px and has an invisible 44px target around it.

## Color

- Modules are blue-grey (`--win`) with near-black title bars.
- Buttons are ivory caps (`--key`). The one main action of a screen is amber (`.key.sun`). A selected switch, such as the current tab or a chosen segment, is backlit peach (`--lamp`) with brown text.
- Links use `--sun-text`. Focus is a 3px ring, yellow at night and white by day.

### Lamps

A lamp always has words next to it or an `aria-label`, so color never carries the meaning alone. The design has no legend, so this table is the only place that explains the colors.

| Lamp | Class | Meaning |
| --- | --- | --- |
| Green | `led ok` | Works: a source or part is up, a track is done, an item is in the library |
| Yellow | `led warn` | Needs attention: signed out, rate limited |
| Red | `led bad` | Failed or not working |
| Red, blinking | `led rec blink` | The current download, in its module and in the menubar |
| Cyan | `led run` | A download in progress, on a result row |
| Grey | `led` | Queued |
| Dark | `led off` | Off: a source switched off, no rate limit |
| Amber, top right corner of a tab | any `led` inside a tab | Something to look at: Downloads has work running or queued, Status has a part that needs attention, or Library has a bulk run or an album upload working. A tab never shows a number, and has no lamp when there is nothing to see. |
| Amber, beside a knob position | `led` in `.rot-labels` or `.fmt-list` | The chosen position |
| Yellow, small, no glow | `led iss` | An album or track has an issue. Nearly every album starts with one, so this lamp stays quiet. |
| Amber, small | `led stg` | An edit is staged and waits for Save |

The track lamps of a download (`.meter`) are green when done, amber and blinking for the current track, red when failed, and dark when not started. Result pills (`.pill`) are green for done, yellow for partial, red for failed, cyan for running and grey for queued. A canceled pill has an outline, and a skipped one a dashed outline.

### Quality labels

Quality labels look like masking tape. The words always name the quality, and the color only groups it.

| Tape | Class | Qualities |
| --- | --- | --- |
| Yellow | `stk hi` | Hi-Res 24/96, Hi-Res Lossless |
| Orange | `stk master` | Hi-Res 24/192 |
| Blue | `stk atmos` | Dolby Atmos |
| Grey | `stk lossy` | MP3 320, AAC |
| Plain | `stk` | CD 16/44.1, Lossless, Mixed quality |

## Controls

- Push buttons (`.key`) are 40px high, 32px in the small size and 54px in the large one. On the phone the default is 46px. Legends are capitals.
- The red knob picks the result type and the blue knob picks the format. Pressing a knob turns it to the next position. The labels next to a knob, each with a lamp, are the real radio buttons. A knob has no printed marks around it. Pointer angles are -75, -40, 40 and 75deg for the type, 45, 75, 105 and 135deg for a Qobuz format, and 45, 90 and 135deg for an Apple Music format.
- The Sources switch names what is searched, such as "All sources" or "Qobuz only", and has one lamp per source. It opens one rocker switch per source. On the phone the switch is a small cap in the corner of the Search title bar.
- On the desktop, an album, a playlist or Download all shows the blue knob with the list of formats. An album also shows the frequency range of the chosen format on a small display. On the phone the caret next to the Download button opens the format menu.
- An album or track lists only the lowest lossless format that covers its quality. A CD album offers CD and MP3 320, without Max and 24/96, and a 24/96 album leaves out Max. When the default goes, the format that covers the release takes its place, since the default would deliver the same files. A playlist mixes qualities, so it keeps every format, as does an item of unknown quality. The knob's angles follow the formats it shows.
- A rocker is on when its top is pressed in. Its paddle shows I on the top half and O on the bottom half, and the current state's mark is the dark one. On also lights the paddle peach. While an album's tracks disagree, Compilation's paddle sits level and both marks are faint. A flip fades the light and the marks over 160 ms. With reduced motion the flip is instant.
- Search and code fields are plain recessed inputs. Displays only show information and never take input.

## Lists

- Desktop lists share one keyboard module (`web/src/lib/keys.ts`). Up and Down arrows, or `K` and `J`, move the row cursor when no panel is open and switch to the previous or next item when a detail panel is open. `Enter` opens the highlighted row, `/` focuses search on Search, Library, and Inbox, and `Esc` closes popups or forms, blurs an active input, closes the open panel, or clears the row cursor in turn. `Shift` with Left or Right arrow cycles across enabled main pages, and `P` followed by `L`, `I`, `M`, `S`, `D`, `T`, or a tab position from `1` to `5` jumps directly to that page. Clicking a title also opens the panel.
- The columns follow the type. Albums show cover, album, tracks, length, quality, status, download and link. Track rows leave out the count. Artists show a round picture and the number of releases, and an open button takes the place of download. Playlists show tracks, length and quality. While a panel is open, the grid drops tracks, length and link (`.g-res-n`).
- Download on a row uses the default format, and the caret next to it picks another one. Both follow the item's quality, as on the album.
- A phone row has the cover, two or three lines and one 46px button. The button queues the item in the default format and then shows its state.
- The Density switch on the desktop's Status page sets how tall the rows are in search results, track lists and History. A preview of two History rows under the switch shows the choice. Compact keeps each row's second line. The phone has no switch, because a shorter row there would lose its quality labels.
- In desktop search results, Download and Retry share a 160px column with the format button. Long versions and source names truncate before the Quality column.
- Search shows the first page from each source in one list. The window title counts what is shown, such as "14 of 31 albums", and scrolling to the end reads the next page. Past about 800 results, Qobuz can repeat items from the end of one page at the start of the next. Search shows such an item once, and the next page starts after everything the source sent.

## Library

See the [Library guide](../../tags.md) for the checks, suggestions and actions each screen supports.

- A suggestion is a strip of masking tape (`.sug`) beside its field, or under it in a narrow panel. One press stages its value. Once a one-value field holds one suggestion's value, the others fold into one tape (`.sug.fold`) that says "2 other" in regular weight, and pressing it shows them.
- The grey knob sorts the album list by Album, Artist, Year or Added. It uses the type knob's pointer angles.
- The album list shows every column in a wide panel. Below 640px of panel width, the year moves into the row's second line and the track count sits under the quality label.
- A display above the fields says which tracks an edit reaches, `ALL 11 TRACKS` or `TRACK 03 ONLY`. The track list starts with an All 11 tracks row, which is the way back from a selected track.
- A staged field has an amber edge, a line with its old value, and a Revert button. Revert drops that one edit, so a Fix can be reviewed field by field.
- A tag that belongs to a single track is read-only at All tracks, with a dashed edge and a lock, and accepts typing once a track is selected. That covers Title, Track, ISRC, the track IDs, track gain and lyrics. On the phone the Title and Track rows don't open, and the other tags aren't shown.
- A per-track ID keeps its suggestion at All tracks, because one press fills every track with its own ID.
- A multi-value tag has one input per value, a remove button on each when there are two or more, and a plain Add value button (`.lf-add`). A single-value field looks the same as before. Pressing a suggestion on a multi-value tag adds it as another value, except on Artists, Album artists and Release type, where it replaces the list. Release type's inputs offer MusicBrainz's types from a `<datalist>`. A Save a file refuses shows its message under the row it names, after a red lamp.
- Delete in the cover dialog stages, like Apply to album. Save cover alone is the one action that writes at once.
- An added custom field shows the same staged look as other edits. A deleted one stays in its row, struck through, until Save.
- All fields is a small rocker in the Editor's title bar. On the phone, the same rocker pattern sets Compilation, and All fields doesn't exist.
- The Save bar sits at the foot of the Editor on the desktop. On the phone it takes a slot above the tab bar, and so does the player. The desktop player sits at the foot of the track list. Both players appear only while a track plays.
- Select and History are caps in the Library title bar, and the bulk run and History open beside the album list. The phone has neither. An album's own History opens on both, from a History cap in the Editor's title bar on the desktop and in the album's title bar on the phone. On the phone the Inbox links an accepted change to its album's History. When the index no longer has the album, the Inbox names the change without a link, as "Change 84 is in History on a desktop".
- Dividers (`.lib-split`) resize the panels by dragging or with the left and right arrows. Below 1100px the panels stack and the dividers go.
- The desktop Inbox uses the same row of panels (`.lib-main`) and the same `SearchField` above the state rotary as Library and Search, so each panel fits the window and scrolls by itself. On Library, Inbox, and Search, `SearchField` submits on Enter, resets and keeps focus on Clear, clears when emptied, keeps trailing spaces while typing, and keeps `?q=` in sync with the address. On Library and Inbox, Enter reloads immediately and Clear reloads the unfiltered list; on Search, Enter retries failed searches and Clear returns to the idle state.
- The filter menu shows how many albums each entry holds. Its groups are Show, Issues, Guide, Sources, Release type and Folders, each shown when it has entries.
- A phone confirm, such as the split warning, is a slot. A desktop confirm is a dialog.

### Smart playlists

On desktop, **Playlists** sits beside the Library title. In a narrow album panel, the title stays available to screen readers while the buttons use the full bar. On phones, **Playlists** sits beside the album search so the filter, Upload and Inbox can share the title bar. Choose **Albums** in the Playlists title bar to return to the same search and scroll position.

The [editor](../../../web/src/pages/PlaylistsPage.vue) shows the file list beside the draft on wide screens. Close the editor with the button on the right. Below 950px, opening a file hides the list. Use the back arrow to return to it. On phones, open one group at a time and expand a rule to edit it. Keep Save and Retry scan reachable with long filenames and long lists of rules. The [playlist guide](../../smart-playlists.md) explains the preview, file conflicts and scan messages.

### Help

Help never shows on a screen at rest, and the design adds no helper text beside a control. The text follows [Navidrome's tagging guidelines](https://www.navidrome.org/docs/usage/library/tagging/) and the measurements in `docs/decisions.md`.

- On the desktop, a note (`.tipbox`) opens 350ms after the pointer reaches a name, and closes when it leaves. Names with a note gain a dotted underline under the pointer. That covers field and tag names, the display that says which tracks an edit reaches, issue names, Standard and Extended, filter entries, suggestions, the Save bar's count, Undo and Redo, and the fixes of a bulk run. A field with nothing worth explaining has no note.
- The `N` key shows the same note for the field the cursor is on. In the app, the note is also the field's `aria-describedby`.
- The menubar's `?` button sits on every desktop page. It opens the Tagging guide on Library and Keyboard shortcuts on other pages. Pressing `?` on any desktop page opens the Help sheet at Keyboard for that page, and `G` opens the Tagging guide. While the Help sheet is open, `G` and `?` switch between Tagging guide and Keyboard, and pressing the active section's key again closes the sheet.
- The Tagging guide's Several artists part says how to tag a single with guests. While the Inbox is enabled, an Agents part says that an agent can research tags and propose them.
- The phone has no hover. A small `?` cap (`.wbtn.q`) sits in the title bar of the album, field and History pages and on each issue. It opens the note in a slot above the tab bar, and the slot links to the Tagging guide page, except on History. The album list stays as it is.
- On a phone 400px wide or less, the album's title bar drops its stripes and uses 6px gaps, so History, Delete and `?` fit. At 340px or less it hides the word Album too, and screen readers still read it. Narrow phone title bars follow the same pattern where needed: Inbox detail uses 6px gaps with its stripes dropped at 400px or less, Search, Memory, and notice slots drop their stripes at 380px or less (with Search ellipsizing its Sources cap and notice slots ellipsizing long titles), Apple Music sign-in drops its stripes at 360px or less, and field and download detail pages drop their stripes at 340px or less with ellipsized headings.

## Accessibility

- Every text color in `tokens.css` passes WCAG AA on every module, panel and field color. The lowest pair at night is 4.5:1, secondary text on the lighter top of a window. The lowest by day is 4.6:1, secondary text on panel blue. Button text on ivory is 11.7:1, backlit tab text 6.6:1, and display text 12.4:1 at night and 8.3:1 by day.
- Lamps and icons carry text for screen readers. The type and format pickers are radio groups, the source rockers are switches, the results are a grid, and notifications are status regions.
- With reduced motion, nothing blinks, spins or slides.

## Reading the sample screens

Use the screens to check spacing, colors and control sizes. The app gets its tabs and actions from the enabled modules. Album covers, dates and counts in the screens are examples.

- The phone theme switch lives on Status. The desktop switch lives in the menu.
- A download shows track progress by count. The API has no percentage for an individual track.
- A run starts with every fix off. The progress meter shows one lamp per album up to 40 albums, then groups albums by lamp.
- Upload and Delete act on a whole release folder. See the [manual checklist](../../manual-checklist.md) for desktop and phone checks.

## Account access

With simple authentication, sign-in follows `MS-desk-account-signin`, `MS-phone-account-signin` and `MS-account-signin-states`: only the unit, a display that names the app, one Sign in key and the Passkey slide, with the key switch on the desktop. The words on the display are Shelf's own, never the server's sentence. The app checks access before mounting the shell. Meanwhile the unit shows CHECKING ACCESS, and a failed check shows NO ANSWER and a Try again key. An expired session opens a modal dialog titled "Sign in again" over the dimmed, inert app and preserves staged edits. The same account resumes without resending actions, and another account reloads the page. A server without accounts shows the first-account form. With `SHELF_AUTH_SETUP_UI=false`, it shows `shelf manage users add` instead.

Status has three rack units below Density: Account, with a display of the username and the passkey count and the sign-out key switch at 120px; Passkeys, with a row per passkey and Rename and Remove keys; and Password, with its three fields in one row and its note on Change password. Each key is as wide as its label, and on the phone the keys are 46px tall. A passkey change that needs fresh proof opens a confirm note under that passkey. None mode has no account controls. Existing download and library history rows show their author beside the current secondary text. No activity page is added. [auth.md](../../auth.md) describes the flows and labels.
