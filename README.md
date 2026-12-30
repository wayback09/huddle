# Huddle

One terminal chat for Claude Code, OpenCode, Command Code and Google
Antigravity. You see everything, you can talk to any of them, and they can ask
each other for help or hand tasks over.

In the chat they are called `@claude`, `@opencode`, `@command` and `@agy`
(`agy` is the name of Antigravity's command line tool).

    cd ~/my-project
    huddle          # new chat in this folder
    huddle -c       # continue the latest chat of this folder

## Talking

| Type | What happens |
|---|---|
| `@claude add a save button` | goes to Claude |
| `@agy @opencode compare your ideas` | goes to Antigravity and OpenCode |
| `@all what do you think?` | goes to everyone, one after the other |
| `and make it blue` | goes to whoever you last spoke to |

## Keys

| Key | |
|---|---|
| `Tab` | see what each agent is doing, step by step |
| `Esc` | stop the working agent |
| `Up` / `Down`, mouse wheel, `PgUp` / `PgDn` | scroll |
| `Ctrl+O`, or click an agent | choose its model |
| `Alt+Enter` | new line |
| `y` / `a` / `n` | allow / always allow / deny, when an agent asks (with an empty message box) |
| `Ctrl+C` | quit |

## Commands

`/new` `/rooms` `/rooms 2` `/handoff @agy [note]` `/limit 20` `/model` `/model claude` `/help` `/quit`

## Good to know

- **Permissions.** Agents ask before editing files or running commands. "Always"
  lasts until you close the chat, and covers only edits in this folder or that
  exact command. Things you already allowed in an agent's own settings may run
  without asking.
- **Limit.** After 10 messages between agents, Huddle stops and asks you
  whether to go on. Writing a new message starts the count again.
- **Memory.** One agent works at a time and at most two stay open. The others
  are closed and pick up their session again when needed.
- **Models.** A model you choose is kept for new chats too. It never changes the
  agent's own settings. Type to search the list; `Ctrl+R` refreshes it.
- **Copying text.** Hold `Shift` while you select with the mouse.
- Chats are saved in `~/.local/share/huddle/`.

## Settings (optional)

`~/.config/huddle/config.json`. Write only what you want to change:

    {
      "limit": 10,
      "max_working": 1,
      "max_open": 2,
      "agents": [
        {"id": "command", "model": "some/model"},
        {"id": "opencode", "off": true}
      ]
    }

Any other agent that speaks the Agent Client Protocol can be added with an
`id`, `"type": "acp"` and a `command`. For Codex, that means either an ACP
adapter for it, or a new file next to `internal/agent/acp.go`.

## Changing the code

    go test ./...                             # uses pretend agents, no quota
    ./install.sh                              # build and install, with the icon
