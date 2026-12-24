# Aniwaffle Engine

A small local program that answers the [VOICEVOX engine HTTP API](https://github.com/VOICEVOX/voicevox_engine) and speaks with [Aniwaffle](https://aniwaffle.com) voices. The VOICEVOX editor can add it as an extra engine, and other tools that accept a VOICEVOX engine address can point at it.

This is an unofficial, independent program. It is not made, approved or supported by the VOICEVOX project, and it contains none of its code, voices or artwork.

## Run

Install the `.vvpp` package in the editor, or start the program on its own:

```bash
./aniwaffle-engine
```

It listens on `http://127.0.0.1:50062`. If no API key is set, it opens a settings page there. The log names the address.

The packages are not signed by Microsoft's or Apple's programs for known publishers, so Windows or macOS may warn about the program or block it.

| Option | Use |
| --- | --- |
| `--port 50062` | Another port |
| `--host 127.0.0.1` | Another address. Anyone who can reach it can spend your credits. Requests must use this address or a loopback address as host name. With `0.0.0.0` they can use any IP address of the computer, but no other name. |
| `--allow-origin https://example.com` | Let a web page use the engine, including its settings and dictionary. Separate several with commas. |
| `--no-browser` | Never open the settings page by itself |
| `--trace` | Log the path of each accepted request |

`ANIWAFFLE_API_KEY` in the environment takes priority over a saved key.

Each request to Aniwaffle names the tool and its version in the header `X-Aniwaffle-Client: voicevox/0.1.2`.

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
| [Tags of Waffle](https://aniwaffle.com/docs/emotion-tags) | Passed on. Anything else in brackets is text and is spoken, for example `[NASA]`. A pair that is not closed is refused by the API. |
| Reading of a phrase, phrase deletion, reading dictionary | Used. The dictionary is a plain replacement of the word by its reading. The longest word wins, then the higher priority. |
| Style | Puts one tag around the line, unless the line has a paired tag of its own |
| Volume, silence before and after, sampling rate, stereo | Used. Stereo is the same sound on both sides. |
| Accent, pitch, intonation, phoneme and pause length, speed | Accepted and ignored. The voice decides them from the text. |
| Morphing, singing, streaming, presets | Not offered |

An `AudioQuery` has no field for the text, so each mora carries a piece of the original writing. Mora lengths and vowels are estimates. Do not use them for exact subtitles or lip sync.

A line can have 20,000 characters after the dictionary, escaping and the style were applied. Free allows 500, counted the same way, so the happy style alone takes 15 of them.

Voices of other suppliers in your workspace are not listed, because they cannot speak with Waffle models.

## Credits and network

Playing or exporting a line uses no credits while its recording is in the cache. A changed text, reading, style, voice, model or source sampling rate (24, 44.1 or 48 kHz) makes a new recording and costs credits again. So does a line whose recording was deleted, could not be saved or gave way to newer ones.

Without a network a request usually fails with status 502 within about 9 seconds. One attempt may take up to 3 minutes, and waiting for other lines or retries comes on top. If the result of a request is unknown, for example after a lost connection, the next play asks for the same result with the same `Idempotency-Key`. The engine forgets it when it stops, and the API keeps results for 24 hours. After that, playing the line again can cost credits a second time.

If you stop waiting for a line, the engine sends nothing more for it. What was already sent may still be charged.

## Commercial use

What you generate on the Free plan is for personal use only. That does not change when you upgrade: delete the cache, then play the line again to make a new recording on the paid plan. Among the built-in voices, only Kohana, Miharu and Shiho may be used commercially, and only when generated on a paid plan.

## Files

- Settings, with the API key as plain text: `aniwaffle-engine/config.json` in your user configuration folder (`%AppData%`, `~/Library/Application Support`, or `$XDG_CONFIG_HOME`, normally `~/.config`). On Linux and macOS the file is created readable only by you. On Windows it has the permissions of that folder. To remove the key, stop the engine first and then delete the file. This also deletes the dictionary.
- Recordings, up to about 500 MB: `aniwaffle-engine` in your user cache folder (`%LocalAppData%`, `~/Library/Caches`, or `$XDG_CACHE_HOME`, normally `~/.cache`). Delete the folder to get new takes.

## Develop

Go 1.27, no other dependencies.

```bash
go test ./...
./build.sh   # writes dist/, needs a shell and python3
```

`voices.json` lists the built-in voices shown before a key is set. Kohana, Miharu and Shiho come first, because their audio may be used commercially when it is made on a paid plan. The order may change. Never change the order of `styles` in `voices.go` or the way style IDs are made: saved projects depend on them.

The tag list in `text.go` is a copy of Aniwaffle's. When Waffle gets a new tag, add it there, or it is read out as text.

MIT license. The program includes the Go standard library, see `licenses/GO_LICENSE`.
