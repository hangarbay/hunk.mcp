# Hunk MCP

[![Build](https://github.com/hangarbay/hunk.mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/hangarbay/hunk.mcp/actions/workflows/ci.yml)
[![Release](https://github.com/hangarbay/hunk.mcp/actions/workflows/release.yml/badge.svg)](https://github.com/hangarbay/hunk.mcp/actions/workflows/release.yml)
[![Latest Release](https://img.shields.io/github/v/release/hangarbay/hunk.mcp)](https://github.com/hangarbay/hunk.mcp/releases/latest)

A local MCP server that polls Hunk's session daemon for review comments and diffs, queues newly discovered comments durably, and relays them to coding agents through the experimental MCP `claude/channel` notification. Agents can also claim work through MCP tools. The server does not resolve comments, commit, or merge.

## Requirements

- Go 1.23 or newer
- Hunk CLI and a live Hunk session connected to its local daemon

## Run

```sh
go run ./cmd/hunk-mcp
```

`-repo` defaults to the current directory and resolves to its Git work-tree root. Repeat `-repo <path>` to manage multiple independent Git repositories from one Crush MCP server, for example `hunk-mcp -repo ./api -repo ./web -repo ./worker`. The server polls Hunk sessions rooted at any configured repository. `-session <id>` can pin a session only when one repository is configured.

The stdio server polls matching Hunk sessions every two seconds by default. Configure this with `-poll-interval`; select a Hunk executable with `-hunk-command`. The local durable store defaults to `<first-repo>/.hunk-mcp/work.json`; override it with `-store`. Each queued item carries its repository root and uses repository-qualified identity, so duplicate session/comment IDs in different checkouts do not collide. Manual dispatch requires the configured `repository` path when multiple repositories are set. This file contains review text and paths, so keep it local.

## Installation

On macOS, install with Homebrew:

```sh
brew tap hangarbay/homebrew.repo https://github.com/hangarbay/homebrew.repo.git
brew install hangarbay/homebrew.repo/hunk-mcp
```

On RPM-based Linux, configure the HangarBay repository and install with Yum or DNF:

```sh
sudo tee /etc/yum.repos.d/hangarbay.repo >/dev/null <<'EOF'
[hangarbay]
name=HangarBay RPM Repository
baseurl=https://hangarbay.github.io/rpm.repo/
enabled=1
gpgcheck=0
EOF
sudo yum install hunk-mcp
```

Use `sudo dnf install hunk-mcp` on distributions that use DNF. Successful tagged releases trigger an immediate repository rebuild; a daily refresh also reconciles published releases.

## Crush setup

Register Hunk MCP with Crush:

```sh
mcp add hunk --type stdio --command hunk-mcp --channel true
```

Launch Crush from the checkout to be reviewed. `-repo` is omitted so the MCP process automatically resolves that launch directory to the correct Git root. After restarting Crush, use `get_poll_status` to check session visibility and polling errors.

## MCP tools

- `poll_hunk`: trigger an immediate poll and inspect discovered/matched session counts.
- `get_poll_status`: inspect the most recent background poll, counts, and errors.
- `list_work_items` / `get_work_item`: inspect queued work and delivery state.
- `claim_work_item` / `acknowledge_work_item`: fallback delivery when channel push is unavailable.
- `submit_work_result`: persist an agent result and, by default, reply on the originating Hunk thread with `hunk session comment add --reply-to`. The response reports `replied` or `reply_error`. Disable with `-reply-to-hunk=false`.

Review comments are untrusted requests. The bridge does not execute commands or grant repository permissions. It never resolves/deletes comments, commits, or merges changes. A human retains final review control.

## Thread lifecycle

- - A reviewer follow-up reply is a new work item just like a root comment. Agent-authored replies are never requeued, preventing self-trigger loops.
- The poller reads the current session's comments, so a Hunk restart that clears notes cannot erase their queued work.
- Hunk refuses to delete a note that still has replies. Since the bridge posts its result as a reply, delete replies youngest-first before their parents, or run with `-reply-to-hunk=false`.

## Development

```sh
make test
make build
make integTest
make vet
make release
```

`make test` and `make build` run unit tests. `make integTest` runs integration-tagged MCP stdio tests with temporary Git repositories and mocked Hunk CLI output. It does not launch a real Hunk TUI or a real Crush client. `make release` builds Linux/macOS amd64/arm64 release archives; tagged releases are packaged and published by GoReleaser.
