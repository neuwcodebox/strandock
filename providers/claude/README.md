# Claude Code Provider

Optional local bridge using the official `@anthropic-ai/claude-agent-sdk`.
Install with `npm ci` and authenticate Claude Code as the Worker OS user.
Configure an absolute bridge script path:

```sh
strandock worker configure provider --provider claude --binary /absolute/path/to/providers/claude/bridge.mjs
strandock worker doctor
```

The adapter uses the SDK session ID, streaming input, permission callback and background task notifications. The provider requires Node.js and a supported Claude account. It does not transfer authentication credentials to the Strandock server.
