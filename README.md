# Aniwaffle Engine

A small local program that answers the [VOICEVOX engine HTTP API](https://github.com/VOICEVOX/voicevox_engine) and speaks English and Japanese with [Aniwaffle](https://aniwaffle.com) voices. The VOICEVOX editor can add it as an extra engine, and other tools that accept a VOICEVOX engine address can point at it.

This is an unofficial, independent program. It is not made, approved or supported by the VOICEVOX project, and it contains none of its code, voices or artwork.

## Run

Install the `.vvpp` package in the editor. To run the program on its own, rename the package to `.zip`, unpack it and start `aniwaffle-engine` (on Windows `aniwaffle-engine.exe`; on Linux and macOS it may need `chmod +x` first):

```bash
./aniwaffle-engine
```

It listens on `http://127.0.0.1:50062` and prints this address. If no API key is set, it tries to open a settings page there. If that port is taken, the program on its own stops with an error. The editor picks another port, says so in a message, and the engine opens the page at its new address. In the editor, **ヘルプ** › **エンジンの利用規約** under **Aniwaffle Engine** always has a link to the page in use.

The packages are not signed, so Windows or macOS may warn about the program or block it.

| Option | Use |
| --- | --- |
| `--port 50062` | Another port |
| `--host 127.0.0.1` | Another address. Anyone who can reach it can spend your credits. Requests must use this address or a loopback address as host name. With `0.0.0.0` they can use any IP address of the computer, but no other name. |
| `--allow-origin https://example.com` | Let a web page use the engine, including its settings and dictionary. Separate several with commas. |
| `--no-browser` | Never open the settings page by itself |
| `--trace` | Log the method and path of each request that passes the checks for host and origin |

`ANIWAFFLE_API_KEY` in the environment takes priority over a saved key, and the page then has no field for a key. To change it, change the environment and start the engine again. A key with a space or line break in it is refused, not corrected.

Each request to Aniwaffle names the tool and its version in the header `X-Aniwaffle-Client: voicevox/0.1.4`.

## Who can use it

The engine has no login, like VOICEVOX's own engine. While it runs, every program on the same computer, also in other user accounts, can speak with it, spend your credits and change its settings and dictionary. In a browser:

| Caller | Speak and read lists | Change settings and dictionary |
| --- | --- | --- |
| The editor, the engine's own page, origins given with `--allow-origin` | Yes | Yes |
| Other pages from this computer (`localhost`), browser extensions | Yes | No |
| Any other web page | No | No |

## What carries over

| From the client | What happens |
| --- | --- |
| Text | Spoken as written. A line break is sent as a space. |
| [Tags of Waffle](https://aniwaffle.com/docs/emotion-tags) | Passed on. Anything else in brackets is text and is spoken, for example `[NASA]`. A pair that is not closed is refused by the API. With **メモ機能** on, the editor removes everything in square brackets before the engine sees it. |
| Reading of a phrase, phrase deletion, reading dictionary | Used. The dictionary is a plain replacement of the word by its reading. The longest word wins, then the higher priority. |
| Style | Puts one tag around the line, unless the line has a paired tag of its own. Only voices with `voice_tags` in their `capabilities` have the nine styles, the others have only ノーマル (normal). All built-in voices have them. |
| Volume, silence before and after, sampling rate, stereo | Used. Stereo is the same sound on both sides. |
| Accent, pitch, intonation, phoneme and pause length, speed | Accepted and ignored. The voice decides them from the text. |
| Morphing, singing, streaming, presets | Not offered |

An `AudioQuery` has no field for the text, so each mora carries a piece of the original writing. Mora lengths and vowels are estimates. Do not use them for exact subtitles or lip sync.

A line can have 20,000 characters after the dictionary, escaping and the style were applied. Free allows 500, counted the same way, so the happy style alone takes 15 of them.

Voices of other suppliers in your workspace are not listed, because they cannot speak with Waffle models.

## Credits and network

A new recording is made when the final text (after dictionary, reading and style), the voice, the model or the source sampling rate (24, 44.1 or 48 kHz) is new. A style that changes nothing, because the line has its own tags, needs no new recording. A repeat uses no credits while the recording is in the cache. Recordings that were deleted or gave way to newer ones are made again. An exported file is not part of the cache.

The editor keeps recordings of its own while a project is open and may play one without asking the engine. After changing the model, save the project and open it again.

Without a network a request usually fails with status 502 within about 9 seconds. One attempt may take up to 3 minutes, and waiting for other lines or retries comes on top. Each line gets one `Idempotency-Key`. Every retry and every later play uses it, after any failure, until the recording is saved on disk. So the line is charged once, also if the connection was lost or the disk was full. The API keeps a result for 24 hours. If it no longer has it (410), the engine stops and says that the line may already have been charged. Only the next play makes a new recording, which can cost credits a second time. So can playing an unsaved line after the engine was restarted, because it forgets the keys then.

If you stop waiting for a line, the engine sends nothing more for it. What was already sent may still be charged.

## Commercial use

What you generate on the Free plan is for personal use only. That does not change when you upgrade: delete the recordings (see below), then play the line again to make a new one on the paid plan. Among the built-in voices, only Kohana, Miharu and Shiho may be used commercially, and only when generated on a paid plan.

## Files

- Settings, with the API key as plain text: `aniwaffle-engine/config.json` in your user configuration folder (`%AppData%`, `~/Library/Application Support`, or `$XDG_CONFIG_HOME`, normally `~/.config`). On Linux and macOS the file is created readable only by you. On Windows it has the permissions of that folder. To remove the key, stop the engine first and then delete the file. This also deletes the dictionary.
- Recordings, up to about 500 MB: `aniwaffle-engine` in your user cache folder (`%LocalAppData%`, `~/Library/Caches`, or `$XDG_CACHE_HOME`, normally `~/.cache`). To get new takes, quit the editor and every other copy of the engine, then delete only the `.pcm` files there. Leave the settings alone: they hold your dictionary and your key.

## Develop

Go 1.27, no other dependencies.

```bash
go test ./...
./build.sh   # writes dist/, needs a shell and python3
```

`voices.json` lists the built-in voices shown before a key is set. Kohana, Miharu and Shiho come first, because their audio may be used commercially when it is made on a paid plan. The order may change. Never change the order of `styles` in `voices.go` or the way style IDs are made: saved projects depend on them.

The tag list in `text.go` is a copy of Aniwaffle's. When Waffle gets a new tag, add it there, or it is read out as text.

MIT license. The program includes the Go standard library, see `licenses/GO_LICENSE`.
