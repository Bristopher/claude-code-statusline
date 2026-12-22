# claude-code-statusline

A status line for [Claude Code](https://code.claude.com) on Windows, as one small Go program.

```
Tue Dec 22 11:20:14 you@PC: cd C:\work\app ; claude --resume        1ebcbf2d-a360-4ff3-aa74-0c0dc6e51a71
Opus 5.6 [ctx  67% 266k/400k] [cache 1h:   47m hit 116k] [5h:  76%tok/4h41m ratio: 0.81] [7d:  51%tok/1d04h ratio: 3.00]
[Fix the login bug]                                                                  last: 12/22 11:19a
```

## What it shows

- **Context against the real limit.** Claude Code reports a percentage of the auto-compact limit but does not send the limit. This
  works it out from the percentage and the token count, so 67% reads as 266k of 400k. It turns yellow when a compaction is near.
- **Prompt cache countdown.** How long the server-side cache still lives, and whether the last turn hit it or wrote it again. It
  blinks under five minutes, because coming back too late means paying for the whole context again.
- **Rate limits as a pace.** Tokens left divided by time left for the 5-hour and 7-day windows. Above 1 you will not run out.
- **Resume command and last activity**, colored by how long the chat has been idle.

Numbers are padded, so the line does not jump around as they change.

## Why Go

The first version was a bash script. On Windows it started about nine processes on every refresh, and some hung and kept using the
CPU. One native program starts no child processes and always exits.

## Install

Needs Go and Windows.

```
go build -ldflags "-s -w" -o "%USERPROFILE%\.claude\statusline.exe" .
```

Then in `~/.claude/settings.json`:

```json
"statusLine": {
  "type": "command",
  "command": "C:/Users/<you>/.claude/statusline.exe",
  "refreshInterval": 15
}
```

Tests: `go test .`

MIT license.
