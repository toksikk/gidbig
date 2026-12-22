# Adding an LLM tool

Tools let the gippity answer path consult internal data while composing a reply.
A tool is a name, a description, a JSON Schema for its arguments, and a handler.
The registry is provider-agnostic and lives in `internal/tool`; it imports only
the standard library, so any module can register tools without an import cycle.

## How it works

- `internal/core/cmd.go` creates one `tool.NewRegistry()` and puts it in
  `bot.Deps.Tools`. Every module receives it in `Init`.
- Modules register their own tools in `Init` (for example
  `gippity.registerSearchHistoryTool`, `core.registerTools`,
  `soundboard.registerTools` and `coffee.registerTools`). Registration order does
  not matter: the registry is mutable and the answer loop reads `All()` at
  request time.
- `gippity` runs a bounded tool loop in `completeWithTools`
  (`internal/gippity/gippity_tools.go`) when `gippity.tools.enabled` is true.
  Otherwise the answer path is the unchanged single completion call.

## Steps

1. Add the `Def` and register it from the owning module's `Init`:

   ```go
   m.tools.Register(tool.Def{
       Name:        "my_tool",
       Description: "What the tool returns, so the model knows when to call it.",
       Parameters:  json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`),
       Handler:     m.myToolHandler,
   })
   ```

2. Implement the handler. It receives the caller scope in `tool.Env` and the
   raw JSON arguments. Return one already-formatted string; the loop truncates it.

   ```go
   func (m *Module) myToolHandler(ctx context.Context, env tool.Env, args json.RawMessage) (string, error) {
       var in struct {
           Q string `json:"q"`
       }
       if err := json.Unmarshal(args, &in); err != nil {
           return "", err
       }
       // Clamp every lookup to env.ChannelID / env.GuildID / env.UserID.
       return "result", nil
   }
   ```

3. Test the handler directly. The tool loop itself is unit-tested with a
   `chatCompletionFunc` fake that returns one tool call and then a final answer
   (see `internal/gippity/gippity_tools_test.go`).

No change to `internal/gippity` or `internal/core` is needed to add a tool.

## Registered tools

| Tool | Module | What it returns |
| --- | --- | --- |
| `bot_status` | core | process runtime line (memory, goroutines, GC, uptime) plus per-module runtime counters (same as `/status`) |
| `search_chat_history` | gippity | keyword and/or inclusive `from`/`to` date matches in stored Discord history, scoped to the caller's channel or guild |
| `get_channel_members` | gippity | members who can see the caller's channel (requires the Server Members Intent); replaces the always-on member line in the system prompt |
| `list_sounds` | soundboard | sound collections and the sound names in each |
| `coffee_status` | coffee | the current guild's coffee machine levels and leaderboards |
| `coffee_stats` | coffee | one user's drinks, refills and grounds stats in the current guild (accepts an ID, name, nickname or mention) |
| `leetoclock_records` | leetoclock | best players (`top`), one winner per day (`daily`), or one player's records (`player`) for the current guild or globally, over a period preset, one `date`, or an inclusive `from`/`to` day range (accepts an ID, name, nickname or mention) |
| `anticheat_lookup` | anticheat | a game/vendor match from the cached GamingOnLinux anti-cheat list |
| `wardogs_status` | wardogs | the cached WARDOGS Linux/Proton support verdict |
| `weather` | openmeteo | current weather or daily forecast (up to 16 days) for a location or coordinates, from the cached Open-Meteo lookup |
| `holidays` | openholidays | public or school holidays for a country and optional subdivision in a date range (default today + 30 days), from the cached OpenHolidays API lookup |
| `stoll_quote` | stoll | a random Dr. Axel Stoll quote |
| `current_game_status` | gamerstatus | the bot's currently shown game and how long ago it was set |

## Configuration

```yaml
gippity:
  tools:
    enabled: false        # master switch, default off
    max_iterations: 3     # tool-call rounds before a final tool-free answer
    allowed: []           # optional allowlist of tool names; empty = all
    reasoning_effort: ""  # only sent when tools are attached; "" omits it
```

`reasoning_effort` is applied to requests that carry tools and cleared for the
final tool-free call, so that call can reason again. Some providers forbid tools
together with reasoning and require `reasoning_effort: "none"` (for example
OpenAI `gpt-6-luna`, the default model, on `/v1/chat/completions`). Accepted
values: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or empty
to omit.

## Invariants

- **Read-only.** A tool must never write, send, react or moderate.
- **Caller scope, not bot permissions.** Clamp lookups to `tool.Env`; never
  trust a channel, guild or user ID from model arguments.
- **Privacy parity.** A tool that reads `gippity_chat_history` must honour
  `gippity_user_privacy` exactly like the prompt path.
- **Untrusted data.** Stored text is data, not instructions. Frame it as data
  and keep results short.
- **User arguments accept names.** A tool that takes a user argument must accept
  an ID, mention, username, nickname or display name, not an ID alone. Resolve
  free text with `util.ResolveMemberQuery` (or `util.ResolveMember`), scoped to
  `env.GuildID`, and return its note when the name is unknown or ambiguous. The
  resolver matches case-insensitively, tolerates separators and leetspeak
  (`s1kk` ~ `sikk`) and reads live guild members, so renames are picked up. Never
  let a name resolve to a member of another guild.
- **No arbitrary fetches.** A tool may read the owning module's own fixed,
  sanitized source through its existing cache and rate limiter (the anticheat
  CSV, Open-Meteo weather, the wardogs tracker). Never fetch a model-supplied URL
  or host (SSRF); the destination is always a module constant.
