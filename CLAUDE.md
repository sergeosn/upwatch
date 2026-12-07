# CLAUDE.md

Source of truth for all agent guidance is [AGENTS.md](AGENTS.md), imported below. Do not add rules here that belong in AGENTS.md — this file holds only Claude Code-specific notes.

@AGENTS.md

## Claude Code specifics

- Per-developer permissions (allow/deny lists) live in `.claude/settings.local.json`, which is gitignored — a fresh clone has none. Keep `.env` and secrets read-denied there.
