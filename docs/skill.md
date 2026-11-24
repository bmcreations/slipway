# The `/install` skill

`skills/install/SKILL.md` is a Claude Code skill. Asked for an install link or
a build on a device, a session runs `slipway build`, reports the link and what
was built, and with `--device` installs the build through loupe.

Grok Build reads the same skill: it loads skills from `~/.claude/skills/` and a
project's `.claude/skills/` unless `[compat.claude] skills = false` is set in
`~/.grok/config.toml`. It skips a project's skills until you trust the project.
For a client that reads neither, register the [MCP server](mcp.md) instead.

Claude Code takes a skill's name from its directory, so link it into a
project's or your own skills directory to call it as `/install`:

```sh
# for one app repository
mkdir -p .claude/skills && ln -s ~/dev/slipway/skills/install .claude/skills/install

# for every project
mkdir -p ~/.claude/skills && ln -s ~/dev/slipway/skills/install ~/.claude/skills/install
```

The skill needs:

- `slipway` on `PATH`, and `slipway serve` running.
- A `.slipway.json` in the repository.
- For `--device`, loupe on `https://localhost:18456` and its token at
  `~/Library/Caches/loupe/token`.

It never installs on a device it hasn't claimed, and it releases the claim
when it is done, whether the install worked or not.
