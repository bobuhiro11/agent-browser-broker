# agent-browser-broker

Share one authenticated Terminal Browser across Codex CLI, Pi, and other agents. Each agent gets its own tab, and all tabs share one browser profile. Terminal Browser runs in the background in Herdr or tmux and comes forward for human sign-in.

## Install

Requires macOS, [Terminal Browser](https://github.com/zenbu-labs/terminal-browser) v0.19.0, and either [Herdr](https://github.com/herdrdev/herdr) 0.9.5 or tmux 3.3+. Use a terminal with Kitty graphics support. The broker uses the Agent Browser binary bundled with Terminal Browser.

Once the first public release is available:

```sh
brew tap bobuhiro11/agent-browser-broker https://github.com/bobuhiro11/agent-browser-broker.git
brew install bobuhiro11/agent-browser-broker/agent-browser-broker
```

Use `brew update && brew upgrade agent-browser-broker` to upgrade. To build from source with Go 1.24+, run `go build -o agent-browser-broker .` and move the binary onto your PATH. If the launcher is outside its standard install location, set `AGENT_BROWSER_BROKER_TERMINAL_BROWSER` to the package's `bin/terminal-browser` path.

## Use

Run these commands from a Herdr or tmux pane:

```sh
agent-browser-broker open https://example.org/
agent-browser-broker snapshot
agent-browser-broker click @e1
```

More examples:

```sh
agent-browser-broker snapshot -i --json
agent-browser-broker fill 'input[name="query"]' 'Example'
agent-browser-broker wait --url '**/results*' --timeout 15000
agent-browser-broker tab new https://example.org/ --label example
agent-browser-broker tab list --json
agent-browser-broker tab example
agent-browser-broker tab close example
agent-browser-broker download 'a.report' ./report.pdf
```

Use `--session` or `AGENT_BROWSER_BROKER_SESSION` to distinguish agents in the same pane. Tab handles are scoped to each session. JSON commands return `success` with either `data` or `error`. Take a fresh snapshot after navigation or human interaction. `close` releases your session's tabs, and `shutdown` stops the shared browser. The profile lives in `~/.agent-browser-broker`.

### Authentication

The same handoff workflow applies to Okta FastPass and MFA, Microsoft Entra ID, Google Workspace, Ping Identity, and Keycloak. The broker pauses automation in the affected tab and tries to show Terminal Browser when it detects one of these signals.

- An OAuth or OpenID Connect authorization request, including on a custom domain or same-origin sign-in route.
- A SAML sign-in request in the URL or a SAML POST form with a visible submit control.
- A visible password field, one-time-code field, input marked for WebAuthn, or CAPTCHA iframe from reCAPTCHA, hCaptcha, or Cloudflare Turnstile.
- A known sign-in URL, such as an Okta tenant, Google Accounts, Microsoft Entra ID, or GitHub sign-in.

Complete all credential entry, MFA, and passkey or security-key approvals in Terminal Browser. Use `agent-browser-broker show` from the original pane if the browser stays hidden and `hide` to return to the original pane while keeping automation paused. In tmux,
`show` places Terminal Browser at the far right of the caller's current window.
`hide` closes the display pane. Closing that pane or its window also leaves
Terminal Browser and its tabs running in the background. Use `agent-browser-broker handoff --reason "Sign-in required"` for a missed prompt, such as a native prompt, a sign-in popup, or a prompt inside a cross-origin frame. A bare HTTP `401` or `403` also needs manual handoff if human input is required.

The broker returns automatically when a fresh, successfully loaded page settles on the original application origin and known path, with no query, fragment, or detected sign-in prompt. The known path comes from the latest successful page on that origin or the requested `open` URL. After returning, the broker hides Terminal Browser and exits with code `76`. Take a fresh snapshot before deciding whether to retry the interrupted operation.

Exit code `75` means human action is pending. Use `agent-browser-broker wait` if the detecting command already exited and you want the broker to watch for the return. Add an owner-only `~/.agent-browser-broker/auth.json` rule for a custom sign-in route, a different return path, or a stronger success check. Set the expected return origin and a success path prefix or visible CSS selector for automatic return. For a manual handoff or an ambiguous return, use `agent-browser-broker resume` after verifying the result. A subsequent `open` can leave the sign-in page.

```json
[{
  "host": "login.example.org",
  "path_prefix": "/sso/",
  "return_origin": "https://app.example.org",
  "success_path_prefix": "/dashboard",
  "success_selector": "#workspace"
}]
```

Use `--action-policy FILE` or `AGENT_BROWSER_BROKER_ACTION_POLICY` with the Agent Browser policy file. Actions that require confirmation stop for manual interaction. The broker manages its own Terminal Browser profile.

### Files

`screenshot [file.png]` captures the selected tab's viewport as PNG. The broker discards a capture if its before-and-after checks detect navigation or sign-in. Downloads and screenshots publish complete, owner-only files without replacing an existing path. The destination filesystem must support hard links.

`download <selector> <path> [--timeout <ms>]` starts one download. `wait --download [path]` observes downloads that start after the wait begins. While a transfer owns browser-wide download routing, other broker operations may report that the browser is busy and background downloads from other tabs may be affected. The broker only returns files attributed to the selected tab. On interruption it attempts to cancel transfers identified for that tab and restore the browser's default routing.

Install the [agent skill](skills/agent-browser-broker/SKILL.md) under `~/.agents/skills/agent-browser-broker/` for Codex or `~/.pi/agent/skills/agent-browser-broker/` for Pi.

## Develop and release

Run `go test ./...` and `go vet ./...`. For integration tests, set `AGENT_BROWSER_BROKER_INTEGRATION` to the packaged Terminal Browser launcher. To also test Herdr, set `AGENT_BROWSER_BROKER_HERDR_INTEGRATION` to the Herdr binary.

Push a stable tag such as `v0.1.0` from the default branch. GitHub Actions builds Apple Silicon and Intel archives, publishes checksums, and updates the Homebrew formula. The workflow token needs write access to releases and the default branch.

[MIT License](LICENSE)
