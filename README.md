# Aniwaffle Engine

A small local program that answers the [VOICEVOX engine HTTP API](https://github.com/VOICEVOX/voicevox_engine) and speaks with [Aniwaffle](https://aniwaffle.com) voices. The VOICEVOX editor can add it as an extra engine, and other tools that accept a VOICEVOX engine address can point at it.

This is an unofficial, independent program. It is not made, approved or supported by the VOICEVOX project, and it contains none of its code, voices or artwork.

## Run

Install the `.vvpp` package in the editor, or start the program on its own:

```bash
./aniwaffle-engine
```

It listens on `http://127.0.0.1:50062` and opens a settings page there for the API key.

| Option | Use |
| --- | --- |
| `--port 50062` | Another port |
| `--host 127.0.0.1` | Another address. Anyone who can reach it can spend your credits. |
| `--allow-origin https://example.com` | Let a web page call the engine. Local pages and browser extensions already can. |
| `--no-browser` | Never open the settings page by itself |
| `--trace` | Log the path of each request |

`ANIWAFFLE_API_KEY` in the environment takes priority over a saved key.

Each request names the tool and its version (`X-Aniwaffle-Client: voicevox/0.1.1`) and nothing about you or your computer.

## What carries over

| From the client | What happens |
| --- | --- |
| Text and tags | Spoken as written. A line break is sent as a space. Tags are passed on untouched. Brackets that are not shaped like a tag are escaped. |
| Reading of a phrase, phrase deletion, reading dictionary | Used. The dictionary is a plain replacement of the word by its reading. |
| Style | Puts one tag around the line, unless the line has a paired tag of its own |
| Volume, silence before and after, sampling rate, stereo | Used. Stereo is the same sound on both sides. |
| Accent, pitch, intonation, phoneme and pause length, speed | Accepted and ignored. The voice decides them from the text. |
| Morphing, singing, streaming, presets | Not offered |

An `AudioQuery` has no field for the text, so each mora carries a piece of the original writing. Mora lengths and vowels are estimates. Do not use them for exact subtitles or lip sync.

Without a network a request fails with status 502 within about 9 seconds. A slow answer may take up to 3 minutes. If a kept connection turns out to be dead, the line is sent once more on a new one. A line that got no answer is asked for again with the same `Idempotency-Key`, so it is charged once.

## Files

- Settings, with the API key as plain text readable only by you: `aniwaffle-engine/config.json` in your user configuration folder (`%AppData%`, `~/Library/Application Support` or `~/.config`).
- Finished lines, up to 500 MB: `aniwaffle-engine` in your user cache folder (`%LocalAppData%`, `~/Library/Caches` or `~/.cache`). A line in it plays again without using credits. Delete the folder to get new takes.

## Develop

Go 1.27, no other dependencies.

```bash
go test ./...
./build.sh   # writes dist/, needs python3 for zip
```

`voices.json` lists the built-in voices shown before a key is set. Kohana, Miharu and Shiho come first, because their audio may be used commercially when it is made on a paid plan. The order may change. Never change the order of `styles` in `voices.go` or the way style IDs are made: saved projects depend on them.

MIT license. The program includes the Go standard library, see `licenses/GO_LICENSE`.
