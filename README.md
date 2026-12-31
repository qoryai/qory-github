# Qory GitHub Integration

This repository is part of [Qory](https://github.com/qoryai/qory). Its README lists every part and how to install Qory.

`qory-github` gives a Qory run a GitHub token for the repositories the run works on,
without the agent ever holding the token.

`qory-github` is a credential adapter for [Forager](https://github.com/qoryai/forager)'s gateway.
For each run it mints a
[GitHub App installation token](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/authenticating-as-a-github-app-installation)
limited to the run's repositories and to the permissions you allow. The gateway keeps the
token outside the agent's container and adds it to the agent's requests to GitHub. Inside
the container, `GH_TOKEN` and `GITHUB_TOKEN` hold a placeholder, so `git` and `gh` work.

## Quick start

### 1. Install

On the machine that runs `qory run`, on its `PATH`. Download
`qory-github_<version>_<os>_<arch>.tar.gz` from
[Releases](https://github.com/qoryai/qory-github/releases) (Linux and macOS, amd64 and
arm64) and verify it against `checksums.txt`, or:

```sh
go install github.com/qoryai/qory-github/cmd/qory-github@latest
```

### 2. Create the GitHub App

```sh
qory-github setup                 # under your account
qory-github setup --org acme      # under an organisation
```

Your browser opens with the App filled in. Approve it. `setup` writes the App's private
key to `~/.config/qory/github-app.pem` (mode 0600) and prints the next steps.

### 3. Install the App

Install it on the repositories your agents work on, at the URL `setup` prints.

### 4. Declare the integration

In `~/.config/qory/forager.yaml`. `setup` prints this block with your App's id and key
file:

```yaml
gateway:
  integrations:
    github:
      settings: {"app_id":123456,"private_key_file":"/home/dev/.config/qory/github-app.pem"}
```

### 5. Select it in a run's policy

List the repositories the run works on, one owner's. Add the other hosts the run needs,
such as the model's API, to `allow`:

```yaml
version: 1
egress:
  mode: enforce
  allow: [github.com, api.github.com]
credentials:
  - {name: github, argument: acme/shop}
```

## Commands

`qory-github` alone lists the commands; `qory-github <command> -h` prints a command's help.

### setup

```sh
qory-github setup [--org ORG] [--name NAME] [--key-file FILE]
```

Creates the GitHub App (private, no webhook, contents and pull requests `write`, metadata
`read`) and writes its private key. Waits up to ten minutes for your approval.

| Flag | Default |
|---|---|
| `--org` | your account |
| `--name` | `qory-github-` and six random hex digits; must be unique on GitHub |
| `--key-file` | `~/.config/qory/github-app.pem` |
| `--api-url` | `https://api.github.com`; otherwise only a loopback host, for tests |
| `--web-url` | `https://github.com`; otherwise only a loopback host, for tests |

- The key file is written with mode 0600, and synced to disk before `setup` says where
  it is, on a filesystem that can sync a file. An existing file is never overwritten.
- GitHub hands out the key once. If the file cannot be written or synced to disk, the key
  goes to `<file>.<random hex>` and `setup` prints where. If that fails too, the error
  names the App and the page where you generate a new key.
- The key is never printed.
- The page `setup` opens, which posts the App's manifest to GitHub, is served on
  loopback at a random path, `http://127.0.0.1:<port>/<32 hex digits>`, the URL `setup`
  prints. A request to that address for any other path but GitHub's redirect back is
  not found, and one naming another address is refused, so a process on the machine
  that does not know the URL cannot read the page's state.
- `--api-url` takes `https://api.github.com` alone, with or without a trailing `/` or
  `:443`, and `--web-url` takes `https://github.com` alone, with or without a trailing
  `/`. For tests, each also takes `http` or `https` on a loopback host (`127.0.0.0/8`,
  `[::1]`, `localhost`) with any port. Anything else is refused before `setup` creates,
  listens on or opens anything. GitHub Enterprise Server is not supported.

### credential

```sh
qory-github credential --settings JSON -- owner/name[,owner/name...]
```

The gateway calls this for each run; you normally don't. It mints a token for the listed
repositories, all of one owner, and prints the gateway's credential document: the token,
`expires_at`, the hosts and paths it applies to, and the placeholders `GH_TOKEN` and
`GITHUB_TOKEN`. Each call mints a new token; nothing is kept.

### describe

```sh
qory-github describe
```

Prints the integration's description: the settings as a JSON Schema and the credential
role. `qory` calls it to check a declaration. No settings, no network. The
description's `links` has the template of the link to a commit on github.com.

### Exit status

- `0`: success. `describe` and `credential` print one JSON document on standard output.
- `1`: failure, a flag a command refuses among them. One line on standard error says
  what failed, never the token or the key. `credential` and `setup` print the flag
  parser's message and their usage before that line when they refuse a flag.
- `2`: no command, an unknown one, or `-h`. Usage or help on standard error.

## Settings

Passed as one JSON document in `--settings`, or under `settings:` in `forager.yaml`.

| Setting | Required | Meaning |
|---|---|---|
| `app_id` | yes | The App's numeric id, or its client id as a string |
| `private_key_file` | yes | Path to the App's private key. Must be a regular file owned by the user running the program, with no permission for group or others, and not a symbolic link. |
| `installation_id` | no | The App's installation on the repositories' owner. Checked with GitHub before a token is minted: an installation on another account is refused. Looked up from the repositories when absent. |
| `permissions` | no | Permissions for the token, each `read` or `write`. Default: `{"contents": "write"}`, with no pull request permission |
| `api_url` | no | GitHub's API, where qory-github sends the App's token, which can mint a token for any installation of the App. Only `https://api.github.com`, the default, with or without a trailing `/` or `:443`, or for tests `http` or `https` on a loopback host (`127.0.0.0/8`, `[::1]`, `localhost`), any port. No other host, path, user, query or fragment. GitHub Enterprise Server is not supported. |

The private key itself (`private_key`) is refused on the command line; use
`private_key_file`. No setting is read from the environment.

`app_id` as a number, and `installation_id`, are integers from 1 to 9007199254740991,
2^53 - 1, the largest integer every JSON reader holds exactly. An integer is read as JSON
Schema reads it, whatever its notation: `42.0` and `4.2e1` are `42`.

## Permissions

A token can get these permissions, `read` or `write`: `actions`, `checks`, `contents`,
`deployments`, `issues`, `metadata`, `pages`, `pull_requests`, `statuses`, `workflows`.

`workflows: write` lets a run change the repositories' workflows, which run with their
Actions secrets, so grant it only to runs that must edit workflows; GitHub refuses a push
that touches `.github/workflows/` without it. An App that `qory-github setup` creates is
granted contents, pull requests and metadata alone, so a token with `workflows: write`
cannot be minted until the App's owner adds the Workflows permission on GitHub.

Refused: `administration`, `secrets`, `environments`, `repository_hooks`, every
`organization_*` permission, `members`, the level `admin`, and an empty `permissions`
(GitHub reads it as "all").

On `api.github.com` the token is set on `GET` and `HEAD` only, so a `write` level other
than `contents` and `workflows` gives a run nothing more than `read`.

A token never gets more than the App has. The App `setup` creates has contents and pull
requests `write` and metadata `read`. For more, for example `issues`, change the App's
permissions on GitHub and accept the change on the installation.

## The address for webhooks

GitHub sends the App's webhooks to `qory-github-server serve` at `public_url` followed by
`/v1/events`. To receive them at another address, for example through a proxy, set
`webhook_url`:

| Setting | Environment variable | Required | Meaning |
|---|---|---|---|
| `webhook_url` | `QORY_GITHUB_WEBHOOK_URL` | no | The full https address GitHub sends the webhooks to, such as `https://hooks.example.com/webhooks/github`. Left out, or an empty variable: `public_url` followed by `/v1/events`. |

- The path has letters, digits, `-`, `.`, `_`, `~` and single slashes, with no slash at its
  end. `serve` does not start with a path that it uses for something else: `/health`,
  `/setup`, `/v1/connect`, `/v1/calls` or a path under one of the last three.
- The proxy forwards the path unchanged to the address in `listen`.
- An App that you create on the setup page gets the address, unless `public_address` is
  false.
- For an App that exists, open the App's settings on GitHub, change **Webhook URL**, and
  turn on **Active** if it is off. Until then, `serve` also receives the webhooks at
  `/v1/events`.

## A copy of the adapter's state

`qory-github-server serve` keeps its state in one file, `qory-github.db` in `state_dir`:
the links to your organizations, its position in Qory Apiary's change feed, and the
webhooks it has not handled. To back the state up, set `state_copy_dir`:

| Setting | Environment variable | Required | Meaning |
|---|---|---|---|
| `state_copy_dir` | `QORY_GITHUB_STATE_COPY_DIR` | no | A folder that `serve` copies `qory-github.db` to at start and then every 5 minutes. Create the folder first, for one adapter only, and make it writable for the user that `serve` runs as. Left out, or an empty variable: no copy. |

- Back up the file from this folder. Do not copy the file in `state_dir`: a copy made
  during a write can be broken.
- The copy contains texts of private issues and comments, so restrict who can read it.
- The copy contains no access key, App key or GitHub token. Back up the access
  key and the enrolment separately: the files `access-key` and `enrolment.json` in
  `state_dir`, or the enrolment in your settings.
- If a copy fails, `serve` goes on, logs an error and keeps the last copy. A copy older
  than 15 minutes is late: read the log.

### Restore the state

1. Stop `serve`. If you also restore Qory Apiary's database, restore it to a moment no
   earlier than this copy. Otherwise the adapter can skip changes, and a run's pull request
   never opens.
2. Copy the file into `state_dir` under another name, such as `restore.db`, then rename it
   to `qory-github.db`. The user that `serve` runs as must own the folder, with mode
   `0700`, and the file, with mode `0600`.
3. If your settings do not contain the enrolment, put `access-key` and `enrolment.json`
   back into `state_dir`, with the same owner and mode as the copy. If the key is lost,
   revoke it in Qory Apiary and put a new enrolment code for the same adapter into the
   file that `enrolment_code_file` names.
4. Start `serve`.

When `state_dir` has no `qory-github.db`, or an empty one, and `state_copy_dir` has a
copy, `serve` does not start, so that a new state never replaces the copy.

After the start, check what happened between the copy and the restore:

- An organization that you connected after the copy is not linked: connect it again in
  Qory Apiary.
- If a run's pull request was closed or merged after the copy, a second pull request can
  open for the same change: close the second one.
- If a condition such as a failed check ended after the copy, a run can start for it:
  cancel the run.

## An App made on an earlier setup page

If you made the App on the setup page of `qory-github-server serve`, and the App has no
**Commit statuses** permission or still has the **Administration** permission, change the
App's permissions and events. `qory-github-server serve` needs Commit statuses and five
events for the
[events about the pull requests of a change request](#events-about-the-pull-requests-of-a-change-request).

1. Open the App's settings on GitHub. For an App of your account, go to **Settings >
   Developer settings > GitHub Apps** and click **Edit** next to the App. For an App of
   an organization, go to **Your organizations**, open the organization's **Settings >
   Developer settings > GitHub Apps** and click **Edit** next to the App.
2. Click **Permissions & events**.
3. Under **Repository permissions**, set **Commit statuses** to **Read-only**. Set it
   before the events: GitHub shows the event Status only when the App has this
   permission. Then set **Administration** to **No access**: `qory-github-server serve`
   does not use it.
4. Under **Subscribe to events**, tick **Check suite**, **Check run**, **Status**,
   **Pull request review** and **Pull request review comment**.
5. Click **Save changes**.

GitHub removes Administration when you save. It asks the owner of each installation to
[approve Commit statuses](https://docs.github.com/en/apps/using-github-apps/approving-updated-permissions-for-a-github-app):
the user, for an installation on a user account, or the owners of the organization.
Until that owner approves Commit statuses, the App keeps working on the installation,
and `qory-github-server serve` reads no commit status there.

`qory-github-server serve` uses the permission and the events for the pull requests of a
change request:

- Commit statuses, `read`: to read the commit statuses of a pull request's newest commit
  and of its base branch's newest commit.
- Check suite: to read the checks of a pull request and of its base branch again when
  the checks on a commit complete.
- Check run: to read the checks of a pull request again when a check starts on its
  newest commit.
- Status: to read the checks of a pull request and of its base branch again when a commit
  status changes.
- Pull request review: to send each review submitted on a pull request to Qory Apiary.
- Pull request review comment: to send each new comment on the lines of a pull request's
  changes to Qory Apiary.

## Pushes that change workflow files

GitHub refuses a push that changes a file in `.github/workflows/` when the App has no
**Workflows** permission. The App that you make on the setup page of
`qory-github-server serve` does not have it. To let Qory Apiary's runs push such changes,
add the permission:

1. Open the App's settings on GitHub, as in step 1 of
   [An App made on an earlier setup page](#an-app-made-on-an-earlier-setup-page), and
   click **Permissions & events**.
2. Under **Repository permissions**, set **Workflows** to **Read and write**.
3. Click **Save changes**.
4. [Accept the new permission](https://docs.github.com/en/apps/using-github-apps/approving-updated-permissions-for-a-github-app)
   on each installation.

Every run that may push can then change workflow files, in every repository the App
covers. A changed workflow can run at the push, before any merge, with the repository's
Actions secrets and a `GITHUB_TOKEN` that has the permissions the workflow asks for.

Without the permission, or until an installation accepts it, GitHub refuses pushes that
change these files, and other pushes work. To end the access, set **Workflows** to
**No access**: later tokens do not have it, and a token that GitHub issued before expires
within an hour.

The `permissions` setting in [Permissions](#permissions) is for `qory-github credential`
and does not change these tokens.

## What the token reaches

This section describes the token that the command `qory-github credential` returns. For
the token of a Qory Apiary run, see
[The token of a Qory Apiary run](#the-token-of-a-qory-apiary-run).

| Host | Auth | Paths, per repository |
|---|---|---|
| `github.com` | basic, username `x-access-token` | `/owner/name.git/*`, `/owner/name/*` (clone, fetch, push, Git LFS batch) |
| `api.github.com` | bearer, on `GET` and `HEAD` only | `/repos/owner/name`, `/repos/owner/name/*` |

- Under `enforce`, these paths are the run's only access to the two hosts. Every other
  path, for example `/user`, `/search` or another repository, is refused before the
  request leaves the machine. Under `observe`, such a request goes out without the token
  and is recorded.
- `/graphql` is not in the list: under `enforce` a request to it is refused, under
  `observe` it goes out without the token. A GraphQL read and a GraphQL write are both a
  `POST` to `/graphql`, so a path rule cannot let a read through and stop a write, such
  as opening a pull request.
- On `api.github.com`, a `GET` or `HEAD` under `/repos/owner/name` gets the token. Any
  other method, such as a `POST` to `/repos/owner/name/pulls`, gets no token: under
  `enforce` it is refused unless the policy's paths list it, and under `observe` it goes
  out without the token. So a run cannot open, edit or comment on a pull request or an
  issue with the token, whatever `permissions` is set to.
- To allow fetch but not push, use `"permissions": {"contents": "read"}`, or limit the
  host to the fetch paths in the policy
  ([Forager contract](https://github.com/qoryai/forager/tree/v0.7.0/contracts/forager/v1#the-policy)).

### The token of a Qory Apiary run

The table in What the token reaches lists the paths of the token that
`qory-github credential` returns. The run credential that `qory-github-server` returns to
Qory Apiary has a list of paths for each purpose and access:

| Purpose and access | Host | Paths, per repository |
|---|---|---|
| `work`, `write` | `github.com` | `/owner/name.git/info/refs`, `/owner/name.git/git-receive-pack` |
| `work`, `read` | `github.com` | the `github.com` paths of the table in What the token reaches |
| `harness` | `github.com` | the `github.com` paths of the table in What the token reaches |

- The `write` credential has one item, for `github.com`, and none for `api.github.com`.
  The token reaches GitHub only for git's push. A request to any other path, such as
  `/graphql`, `/owner/name.git/git-upload-pack` or `/repos/owner/name/pulls`, gets no
  token. A query string is not part of a path, so `/owner/name.git/info/refs` is covered
  for both services, `git-receive-pack` and `git-upload-pack`.
- The `read` credential and the credential for a harness have items for `github.com`
  alone, and none for `api.github.com`. No request to a REST path or to `/graphql`,
  such as the calls of `gh pr create`, gets the token.
- Qory-github asks GitHub for the `write` token with `contents: write` and
  `workflows: write`, or with `contents: write` alone when the installation does not grant
  Workflows, see [Pushes that change workflow files](#pushes-that-change-workflow-files).
  The token cannot open, edit or comment on a pull request: it has no pull request
  permission. Qory-github asks for the `read` token and the token for a harness with
  `contents: read` alone. GitHub adds `metadata: read` to every token.
- A run with the access `write-no-push` (a checkout that is writable but cannot push)
  gets the `read` credential: Qory Apiary sends the call with access `read` for it.
- A call for `work` with access `read` may list several repositories of one connection
  in `resources`. Qory-github mints one token with `contents: read` for those
  repositories, and answers one credential with the paths of each repository. A call
  with access `write` lists one repository. If a repository is not a live repository of
  the installation that the call's connection is linked to, the call fails with
  `403 resource_not_covered`.
- The answer has at most 16 items of 1 to 32 paths each, so at most 512 paths together.
  A `read` call adds 2 paths for each repository, so the 250 repositories that one call
  may list fit. A host that has more than 32 paths has several items of at most 32
  paths, and no path is in two items.

### What the agent sees

- `GH_TOKEN` and `GITHUB_TOKEN` hold `qory-sets-the-credential-outside-the-enclosure`, a
  placeholder so `gh` starts.
- The gateway terminates TLS for the hosts of the credential with a certificate the
  container trusts: `github.com` and `api.github.com` for `qory-github credential`, and
  `github.com` alone for a Qory Apiary run. It sets the token on requests to the paths in
  the table in What the token reaches, or for a Qory Apiary run in the table in
  [The token of a Qory Apiary run](#the-token-of-a-qory-apiary-run).
- Under `enforce`, a request to another path gets `403` and a line such as:

  ```text
  qory: GET api.github.com/user denied by policy (mode enforce): no path rule of the run's covers it
  ```

### Push and pull requests

qory pushes the commits a run leaves, in its push step after the session: it runs `git
push` over HTTPS through the run's host proxy and the gateway behind it, which sets the
token on `github.com`. Inside the container, `git` and `gh` reach GitHub through the
gateway, which sets the token on the `git` calls below and on none of the `gh pr`
commands in the table.
The table is for the token of `qory-github credential`; the token of a Qory Apiary run has
the paths in [The token of a Qory Apiary run](#the-token-of-a-qory-apiary-run).
The Calls column is from git 2.39 and gh 2.100:

| Command | Calls | Needs |
|---|---|---|
| `git clone`, `git fetch` | `info/refs`, `git-upload-pack` on `github.com` | `contents: read` |
| `git push` | `info/refs`, `git-receive-pack` on `github.com` | `contents: write` |
| `gh pr create`, `gh pr edit`, `gh pr comment`, `gh pr view` | `/graphql` on `api.github.com` | not available: `/graphql` gets no token |

- The remote must be HTTPS. A remote over SSH gets no token.
- A REST read under `/repos/owner/name/*`, a `GET` or `HEAD`, gets the token; to read
  the pull requests of a private repository, set `permissions` with
  `"pull_requests": "read"`. Any method other than `GET` and `HEAD` to
  `api.github.com`, such as a `POST` to `/repos/owner/name/pulls`, gets no token
  whatever `permissions` is set to. Open the pull request on your machine with your `gh` login, outside the
  run, as `bin/open-draft` does.

The harness module in [`modules/github`](modules/github/README.md) contains
`bin/open-draft`, a POSIX `sh` program that uses `gh`. After `qory run` pushed the branch
of a run that has no run code, qory runs it on your machine with your `gh` login. It
prints the GitHub address of each commit and opens or edits the draft pull request of the
branch, or a ready one where the repository cannot have drafts. It pushes nothing and
needs `gh` logged in; without a login it exits with status 3 and asks you to run
`gh auth login`.

### Repositories in Qory Apiary

`qory-github-server serve` lists each repository of the App's installations to Qory Apiary
as a collection. The collection's `ref` is the repository's id on GitHub in decimal, such
as `1296269`, so a rename or a transfer of the repository keeps the `ref`. The collection's
target is that `ref` and, as optional data, the address of the repository: `system`
`github.com` and `path` `owner/name`. After a rename, the next listing has the new `path`
under the same `ref`. The collection's `default_ref` is the repository's default branch;
when the default branch changes, serve lists the repositories again. Each issue is an
item whose target has the same `ref` and address.

### Pull requests in Qory Apiary

`qory-github-server serve` sends Qory Apiary each open pull request of each repository
that Qory Apiary links, whether a run or a person opened it, and one from a fork too,
with a signed `POST /v1/changes-seen`. Qory Apiary shows them, and links them to
work items. The adapter decides no link.

Each pull request is sent with:

- `ref`: its number as GitHub shows it, such as `#34`, and `url`, its page on GitHub;
- `change_kind`: `pull-request`;
- `title`: the first line of its title, cut to 256 characters;
- `links`: the addresses of the issues that GitHub records the pull request as closing,
  such as one that its description names with `Fixes #12`, 32 at most;
- `urls`: the https addresses in its description, 32 at most;
- `texts`: its head branch, then the first line of each of its 64 newest commit
  messages, newest first, 64 texts at most. A text longer than 300 characters is left
  out, never cut, since a cut text can end inside a ticket's key;
- `write_path`: its head branch when the head branch is in the same repository; none for
  a fork or a head repository GitHub does not return. A branch longer than 255
  characters, or with a character a line may not have, has none;
- `base_ref`: the branch that it targets, from a fork too. A branch past the limits of
  `write_path` has none, and then the pull request has no `write_path` either;
- `author_name`: the GitHub login of who opened it; none when GitHub returns no author;
- `created_at`: when it was opened; none when GitHub returns no time;
- `body`, with `body_format` `markdown`: its description, cut to 65536 characters; none
  when it is empty, or when the pull request does not fit 1 MiB with it.

The adapter reads a pull request with one GraphQL request when GitHub sends the webhook
`pull_request` with `opened`, `edited`, `reopened` or `synchronize`, and sends it while
it is open. Each periodic check sends a listing of the repository's open pull requests:
one GraphQL request for each 25 pull requests, and parts of at most 100 pull requests
and 1 MiB. The last part says that the listing is complete, unless a pull request was
left out, such as one whose title has no visible character.

The adapter sends each body once. When Qory Apiary returns 429, the adapter waits for
its Retry-After, reads the pull request again and sends it again, 5 times at most. A
body that does not reach Qory Apiary, or a listing part that fails, is not sent again:
the next periodic listing reports the pull request.

If Qory Apiary does not take `POST /v1/changes-seen` yet, its endpoint returns 404: the
adapter sends nothing more, and logs at most once a day that Qory Apiary does not take
changes seen yet. The next periodic check after the upgrade of Qory Apiary sends every
open pull request.

### Pull requests of a change request

`qory-github-server serve` opens or updates the pull request for each
`change_request` entry of the kind `pull-request` that Qory Apiary writes to its change
feed, one entry and so one repository at a time. The description of the adapter lists that
kind in `roles.source.change_kinds`, and its words, `pull request` and `pull requests`, in
`roles.source.change_nouns`. It calls GitHub's REST API, and GitHub's GraphQL API to mark
a draft ready for review or turn a pull request into a draft, with an installation token
of the App for that one repository, which has `pull_requests: write` and
`contents: write` and no other permission. Without `contents: write`, GitHub refuses to
mark a draft ready for review. The App needs the permissions Pull requests: read and
write, and Contents: read and write, on its installation; an App that `qory-github setup`
creates has them. The run and its machine hold no token for this.

For each entry, the adapter:

- Finds the repository by the `collection` of the entry's target, the repository's id on
  GitHub, and reads its current name, so a repository that was renamed still gets its
  draft. The target's address, where it has one, is checked only for its `system`, which
  must be the host of the GitHub the adapter reaches (`github.com`), and for a `path` of
  the shape `owner/name`; an entry with any other address is logged and passed. An
  entry whose `must_understand` the adapter cannot meet (see below) is reported as
  `refused` before the adapter checks its address.
- Checks the entry's `handed_over`, which decides whether the pull request is a draft:
  `false` while the change request is being worked on, `true` once it is handed over for
  people to review. An entry without `handed_over`, or with a value that is not `true` or
  `false`, gets a failure report with the reason `refused` and a `detail` that starts with
  the fix, and nothing is sent to GitHub.
- Checks the entry's `data`, which has the members of the `pull-request` artifact type
  (the type's schema in the Qory harness is the source of the members): `branch` and
  `base_branch`, names that git accepts, each one line; `head`, `base` and each of
  `commits`, a commit whose `address.path` is a full commit id and whose `collection` is
  one line of 1 to 200 characters; at least 1 of `commits`, and no limit from the adapter
  on their number (the contract limits an array in `data` to 1024 items, so an entry has
  at most 1024 commits and the reply to Qory Apiary at most 1024 commit addresses; a reply
  of more than 1 MiB is not sent, and the log has the error); `steps`, a list, each with a
  full commit id and a `step` of 1 to 128 characters on one line; and `earlier_commits`,
  a whole number from 1. A `draft` in the data is ignored. One line has
  no control character, no U+2028 or U+2029, and no format character other than U+200C
  and U+200D. The `target`, `title` and `text` of the data are ignored: the adapter uses
  those of the entry. Data that breaks a rule gets a failure report with the reason
  `refused`, and a `detail` that has the member and, for a stopped character, its code
  point.
- Checks the entry's `title` and `text` before it sends anything to GitHub. A title that
  has a control character, U+2028, U+2029, or a format character other than U+200C and
  U+200D, or has no character that is not a space, U+200C or U+200D, gets a failure report
  with the reason `refused` and a `detail` that starts with the fix. A `text` that has a
  line that is `<!-- qory:start -->` or `<!-- qory:end -->`, with spaces, tabs or a
  carriage return after it, gets the same report, because the adapter writes the `text`
  between those two lines and such a line would end the block early on the next update.
- Sends Qory Apiary the address of the base commit and of each listed commit,
  `https://github.com/owner/name/commit/<commit>`, in the `data` of the reply.
- Looks for the pull request to update. When the entry has `previous.address` and its
  `ref` has the form `#31`, "#" then a pull request number (decimal digits, no sign, no
  leading zero, at most 9223372036854775807), as the adapter's reply writes it, the
  adapter requests that pull request of the repository from GitHub, and uses it,
  whatever its state, when it is from the entry's branch in that repository and the
  App's bot opened it. Otherwise, it lists the open pull requests from the head branch
  of the entry in that repository, and takes the one with the highest number that the
  App's bot opened. It never looks by the base branch: a pull request from a fork is not
  that pull request, and a pull request into another base branch is. A closed or merged
  pull request found only by the branch is not used: an entry with no `previous.address`,
  or with one that is unusable or gone, makes the change at the target, so a branch with
  only closed or merged pull requests gets a new pull request, with the action `created`.
  If GitHub refuses the new pull request because the branch has no commits that the base
  lacks (422), the entry gets a failure report with the reason `refused` and the fix "Push
  a commit that the base branch lacks, then run the stage again." If GitHub refuses it
  because another pull request from the branch into the base branch is open (422), such
  as a person's, the entry gets the reason `refused` and the detail "Another pull request
  is open on branch qory/x. Close it, then run the stage again." The pull request of an
  App renamed since serve started is updated, not refused.
- Opens a pull request from the branch into the entry's `base_branch` when it finds
  none, as a draft when `handed_over` is `false`, and ready for review when it is
  `true`. If GitHub refuses the draft because the repository cannot have draft pull
  requests (422 "Draft pull requests are not supported in this repository.", as for a
  private repository on GitHub Free or GitHub Pro), it opens a ready pull request with
  the same title and text, and reports the state `open` with the action `created`. It
  never changes the base branch of an existing pull request, so a later entry with
  another `base_branch` edits the same pull request and leaves its base as the person
  set it.
- Changes neither the title, the description nor the state of a pull request at
  `previous.address` that is closed or merged, and reports its state (`closed` or
  `merged`) with the action `kept`.
- Changes an open or draft pull request only where something differs, and reports
  `updated`, or `kept` when nothing differs. It changes the title and the description
  first. Then it marks a draft ready for review when `handed_over` is `true`
  (`markPullRequestReadyForReview`), and turns a ready pull request into a draft when
  `handed_over` is `false` (`convertPullRequestToDraft`). Qory Apiary writes an entry again
  when only `handed_over` or `verification` changed, and the adapter updates the pull
  request at its `previous.address` the same way. Where the repository cannot have draft
  pull requests, the pull request stays ready, with no failure report. A GraphQL error of
  the type `FORBIDDEN` or `NOT_FOUND` gets a failure report with the reason
  `not_permitted`, and one of the type `UNPROCESSABLE` gets one with the reason
  `refused`. The adapter sends a mutation again after `RATE_LIMITED`, up to 5 times.
  After a rate limit that holds, an error with no type, or another type, it applies the
  entry again, as for a 5xx status, and when the retries end, after a day, it reports the
  entry as `unreachable`. A pull request with no `node_id`, or a GraphQL answer with no
  `isDraft`, gets a failure report with the reason `refused` at once.

The adapter reads the change feed as a reader that may be older than Qory Apiary:

- It skips an entry of a kind it does not apply, and an entry whose `must_understand`
  lists a pointer that it does not define or is not a list of JSON Pointers. It moves
  its cursor past the entry and logs one line for it.
- It ignores a member that it does not define, in the feed's answer, in an entry, in
  `target` and in `previous`. A `previous` with only such members is empty: the entry
  has no previous title.
- It reports a `change_request` entry whose `must_understand` lists a pointer that it
  does not define, or is not a list of JSON Pointers, as `refused`, with a `detail` that
  starts with the fix. A pointer below `data` is defined when it points to a member of
  the `pull-request` data: `target`, `title`, `text`, `branch`, `base_branch`, `head`,
  `base` and each of `commits` with their `collection` and `address`, `steps` with `commit`
  and `step` for each, and `earlier_commits`.

The adapter reads the other documents that Qory Apiary sends it the same way: the
connect pass, the setup pass, the answer to the grants, the answer to the secrets
request and the secrets that it seals. It ignores a member that it does not define. A
name matches only in exact case in these documents, in the feed, in a call and in the
data of a change request: `Token` is not `token`, so it is a member that the adapter
does not define, whatever its order beside `token`. A member that appears twice in an
object, at any depth, stops the reading of the document: a page of the feed stops and is
read again after the feed's backoff, with its cursor where it was; a call is answered as
a call that is not valid; a refusal has no code, so its status decides, as for a refusal
that the adapter cannot read; and a pass or an answer is not read. It does not read a
document whose `must_understand` lists a pointer to a member that it does not define, or
is malformed: it logs a line that starts with the fix (`use a reader that defines
"/zz"`), and for a pass the adapter shows the page for a link that is not valid. It also
does not read a document that is not one JSON object, that has data after the object, or
that has anything, such as a space or a byte order mark, before the opening brace. The
body of a refusal is read the same way: when the adapter does not read it, the answer
has no refusal code. A 409 `connection_ended` that the adapter reads ends the
connection; a 409 or a 403 without a code does not. The grant report is sent again after
every answer that is not final: a 409 `pass_unknown`, a 403 `connection_unknown`, a 409
`connection_suspended`, a 403 or a 409 without a code, and a failure that can pass, such
as an outage, a timeout or a 429. The waits double from 2 to 60 seconds, also while the
connection is suspended, until the connect return expires, 300 seconds after the
connect; nothing changes until then. When the connect return expires, the adapter stops
the report and drops the installation's link and the records of its repositories, unless
Qory Apiary's copy of the grants contains the grant, and the person connects again. The
grant end and the first listing are sent again after a wait, with a backoff, on a 409 or
a 403 without a code or a 409 `connection_suspended`, and nothing changes. A disconnect,
an item or a comment that gets a 409 or a 403 without a code is sent again by the
worker, with its backoff, or by the next pull round. A disconnect, an item or a comment
that gets a 409 `connection_suspended` is not sent again after a wait: the adapter keeps
the repository's records and the next pull round sends it on its periodic check. A 403
without a code never counts toward the end of a connection. A 403 with a code, such as
`connection_unknown` or `forbidden`, and a 400 or 413, with or without a code, are
handled as before.

The adapter sends Qory Apiary one reply for the entry, with the entry's target, the
`address` of the pull request (its `url`, and as `ref` its number as GitHub shows it,
such as `#31`) and the `action` (`created`, `updated` or `kept`). The `data` of the reply
has the commit addresses and the pull request's `number`, `title` and `state` (`draft`,
`open`, `closed` or `merged`). An entry that fails for good gets a failure report, as
below, and no reply. While an entry fails and may succeed on a retry, for example after
a 5xx status, the adapter applies the entry again, and the entries after it for the
same repository wait. When the retries end,
after a day of failures, it reports the entry as `unreachable`. If Qory Apiary does not
take the reply for a day more, the adapter reports the entry as `unreachable`, with a
`detail` that states that the pull request exists. The cursor of the feed is in the store;
only which entries of the current page are done is in memory. An entry whose reply fails
is applied again after the wait, and a restart of `qory-github-server serve` applies the
entries of the page again. If an entry has no usable `previous.address`, and a person
closes or merges its pull request before the entry is applied again, the repeat opens a
new pull request.

The description has one marked block: the line `<!-- qory:start -->`, the run's text,
and the line `<!-- qory:end -->`. GitHub does not show the two lines. A marker line may
have spaces, tabs or a carriage return after the marker. An empty description becomes
the block alone, with no blank line before it. On an update of any other description, the
adapter finds the first end line that has a start line before it, and pairs it with the
last start line before that end line. It replaces the text from the start of that start
line through the end marker with the new block, and every other character stays, the
text before and after the block and anything after the end marker on its line. The
block's line breaks are CRLF when the first line break of the description is CRLF,
otherwise LF. When no start line is followed by an end line, as when a person removed a
marker, the adapter adds a blank line and a new block at the end of the description and
changes nothing else.

When the entry has `verification`, the adapter keeps one comment with the outcome on the
pull request, also on a closed or merged one:

```markdown
**Verified: 1 of 2 criteria met**
Newer changes have not been verified.

✓ The list has ten widgets · proof
✗ The footer opens the right page · film

**Look at this before you merge**
Reminders are turned off.

Checked on commit 6eaefe6 · Open in Qory
```

- `proof`, `film`, `picture` and `Open in Qory` are links to Qory Apiary.
- The adapter finds the comment by its first line, `<!-- qory:verification -->`, which
  GitHub does not show, and by its author, the App's bot. It edits the comment when the
  outcome changes, and never posts a second one. An entry without `verification` leaves
  the outcome as it is.
- "Newer changes have not been verified." is there while the newest commit of the pull
  request is not the one that was checked. The adapter adds or removes the line after
  each push, or at the next periodic check when the webhook did not arrive.
- The texts of the criteria and the sentences are shown as plain text: they mention no
  one and make no link.
- When only the comment changed, the action is `updated`.

The adapter changes the title to the run's title only while the pull request's title
equals `previous.title` of the entry. A title that a person edited
stays. The description of the run is at most 20000 characters and the title at most 256;
GitHub keeps at most 65536 characters in a description, and an update that would pass
that is reported as `too_long` before GitHub is asked. The title in the reply to Qory
Apiary is the pull request's title without the characters that the title rule stops, as
above; the pull request keeps its title. When that leaves no character that is not a
space, U+200C or U+200D, the reply has the run's title.

When the adapter cannot do what an entry asks for, and a retry cannot change that, it
sends Qory Apiary a failure report for that entry with one reason and a `detail`. The
`detail` is one line of at most
1000 characters: the fix for that case, as a sentence that says what a person does, then
GitHub's status and message when GitHub's answer caused the failure, with no token, no
header and no address with a password.

| Reason | Cause |
|---|---|
| `not_permitted` | GitHub returned 404 for a request about the pull request, or 302 or 307 to the lookup of the installation, or 403 for something other than a rate limit, or GraphQL returned an error of the type `FORBIDDEN` or `NOT_FOUND` to the change between draft and ready, or the App has no installation on the repository, or the installation is suspended, or GitHub returned 401 until the retries ended, also for the token of the installation. The fix is to give the App the permissions Pull requests and Contents: read and write, and access to the repository. |
| `target_gone` | GitHub returned 404, 410, 301 or 308 for the read of the repository by its id, or 301 or 308 for the lookup of its installation or for a pull request call. The fix for the read by id is to check that the repository exists and the App's installation reaches it. The fix for the lookup or a pull request call is to link the repository by its new name. |
| `too_long` | The run's title or description is over 256 or 20000 characters, or the description of the pull request would pass 65536 characters, or GitHub's 422 says a text is too long. The fix names the text to shorten. |
| `refused` | The entry's `change_kind` is not `pull-request`, or its `must_understand` lists a pointer that the adapter does not define or is not a list of JSON Pointers, or its `handed_over` is missing or is not `true` or `false`, or GraphQL returned an error of the type `UNPROCESSABLE` to the change between draft and ready, or GitHub's answer has no `node_id` for the pull request or no `isDraft` after the change, or its `data` breaks a rule of the kind, or its `title` has a character that the title rule stops or no character that is not a space, U+200C or U+200D, or its `text` has a marker line, or its `verification` breaks a rule of the contract, or GitHub's 422 says the head branch or the base branch does not exist (the fix is to push the branch again, or to create the base branch), or GitHub returned 400, or 422 for any other cause than a length limit (a 422 for a draft in a repository that cannot have draft pull requests is not refused: the adapter opens a ready pull request), or another 4xx status that a retry does not change, also from the lookup of the installation, or an answer that arrived but cannot be used (it is no JSON of the documented shape, or it is larger than the limit), or an error that is neither an answer nor a failure to reach GitHub, or a 422 that says a pull request exists when none is found, after the retries ended, or a 422 that says a pull request exists when another pull request from the branch into the base branch is open and none of the App's: the same request fails again. The `detail` has GitHub's status and message, or for a GraphQL error its type and message, except in two cases. For a `must_understand` that the adapter cannot meet and a `handed_over` that is missing or not `true` or `false`, the `detail` starts with the fix, has the pointer when there is one, and has no GitHub status or message. For another pull request that is open, the `detail` is the fix alone. |
| `unreachable` | GitHub timed out, did not connect, closed the connection while its answer was read, was busy, rate limited or returned 5xx for a day, or GraphQL returned a rate limit, an error with no type or a type other than `FORBIDDEN`, `NOT_FOUND` and `UNPROCESSABLE` for a day. Each entry is reported by the last error of its tries. |

### Events about the pull requests of a change request

`qory-github-server serve` tells Qory Apiary when a pull request of a change request
needs attention, is merged or closed, is ready for review, or has checks that run or have
ended with none failed, and when each of these ends. The adapter watches each pull
request that it opened or updated from a `change_request` entry, and the base branch that
the pull request goes into. It sends Qory Apiary a work item event about each: a signed
`POST /v1/work-item-events`.
It never brings a pull request's branch up to date with its base branch, never merges a
pull request, and starts no run.

| Kind | Sent when | Ended when |
|---|---|---|
| `change.conflicted` | The pull request has merge conflicts with its base branch. | The conflicts are gone, or the pull request is merged or closed. |
| `change.out_of_date` | The pull request is behind its base branch. | The pull request is up to date, merged or closed. |
| `change.checks_failed` | A check failed on the pull request's newest commit. | The checks pass, the pull request gets new commits, or the pull request is merged or closed. |
| `change.base_failed` | A check failed on the newest commit of the base branch. | The checks on the base branch's newest commit pass. |
| `change.review_commented` | Someone comments on the pull request or submits a review. | Never: each comment is one event. |
| `change.accepted` | The pull request is merged. | Never: a merge is one event. |
| `change.closed` | The pull request is closed without merging. | The pull request is reopened, or merged after it is reopened. |
| `change.handed_over` | The pull request is ready for review. | The pull request is converted to a draft. |
| `change.checks_running` | A check runs on the pull request's newest commit. | Every check on that commit finished, the pull request gets new commits, or the pull request is merged or closed. |
| `change.checks_passed` | Every check on the pull request's newest commit ended, and none failed. | A check runs again or fails, the pull request gets new commits, or the pull request is merged or closed. |

- Each event has a summary, one line that a person reads in Qory Apiary, such as "The
  pull request is 3 commits behind main." An event that ends is sent again with the
  state `cleared` and a summary such as "The pull request was merged."
- When the pull request or its base branch gets new commits, the adapter ends the event
  about the old commits, and sends a new event when the condition holds for the new
  commits. For `change.base_failed`, the event about the old commit stays open until
  the checks on the new commit finish. If the new commit has no checks, the event stays
  open until the checks of a later commit finish.
- `change.checks_failed`, `change.checks_running` and `change.checks_passed` of one pull
  request are sent in order: a new event waits until Qory Apiary has answered each older
  one, or the adapter has dropped it. Other events do not wait.
- Right after the adapter opens or updates a pull request, it reads the pull request
  once to learn whether the pull request has merge conflicts. While GitHub has not yet
  worked out whether the pull request has merge conflicts, `change.conflicted` does not
  change, and the adapter reads the pull request again after 10 seconds, 30 seconds, 90
  seconds and 5 minutes, then every 15 minutes until GitHub has the result.
- A check fails when a check run ends as `failure` or `timed_out`, or a commit status is
  `failure` or `error`. A cancelled, skipped or neutral check run is not a failure.
- `change.checks_failed` lists up to five of the failed checks by name in
  `failed_checks`. A check of GitHub Actions also has its `log`: the output of the step
  that failed, without time stamps and colour codes, at most its last 65536 characters.
  The adapter shortens the logs further when the event would reach 1 MiB. It reads them
  when it sends the event, for 30 seconds at most, and does not keep them. When a log
  cannot be read, the event has the check's name alone. When another check of the same
  commit fails, the adapter sends the event again with the new list.
- A check runs while a check run has not completed, such as one that is queued, in
  progress or waiting for an approval, or while a commit status is `pending`. When one
  check fails while others still run, both `change.checks_failed` and
  `change.checks_running` are open.
- `change.checks_passed` lists every check by name in `checks`, each with a `state`:
  `passed` for a check run that ended as `success` or a commit status that is `success`,
  and `no_result` for any other end that is not a failure, such as a skipped, neutral or
  cancelled check run. When the list changes for the same commit, the adapter sends the
  event again with the whole list. It sends no `change.checks_passed`, and ends an open
  one, when the commit has no checks or more than 1000, when the event would reach 1 MiB,
  or when the adapter cannot read commit statuses, because one of them could have failed.
- Each event has a key, the state of the pull request that the event is about. For
  `change.accepted` the key is the merge commit. For `change.closed` and
  `change.handed_over` the key is the pull request's newest commit when it was closed or
  became ready for review; new commits after that do not change it. For
  `change.checks_running` and `change.checks_passed` the key is the newest commit, as for
  `change.checks_failed`.
- A pull request that the adapter opens ready for review, not as a draft, gets
  `change.handed_over` at the first check.
- The adapter keeps checking a merged or closed pull request until Qory Apiary takes its
  `change.accepted` or `change.closed`, for 30 days after the merge or the close at
  most. `change.handed_over` stays as it was when the pull request is merged or closed.
- The adapter sends each comment in the pull request's conversation, each comment on a
  line of its changes, and each review submitted on it, from people and bots alike. It
  does not send the comment that it keeps with the outcome of the verification. A
  review with no text is sent only when it approves or requests changes. The event has
  the comment's text, its author's GitHub login and a link to the comment. An edited or
  deleted comment sends nothing.
- The description of the adapter lists the ten kinds in `roles.source.event_kinds`,
  each with the line that Qory Apiary shows for it.

The adapter sends an event when a webhook from GitHub shows a change. It also checks
each pull request and base branch again once per sync interval (the periodic check), so
an event whose webhook did not arrive is sent at the next periodic check. The sync
interval is 3600 seconds unless Qory Apiary sets another, from 900 to 86400 seconds.

The adapter checks a pull request from the first `change_request` entry that it applies
to it, whether the entry opened, updated or kept the pull request. A pull request that an
earlier `qory-github-server` opened is checked once the next entry for it is applied.

The adapter needs the permission Commit statuses: read and the events Check suite,
Check run, Status, Pull request review and Pull request review comment. The setup page
of an earlier `qory-github-server serve` did not give them to the App. An App made on
the setup page of this `qory-github-server serve` has them all. To add them to an App
made earlier, follow
[An App made on an earlier setup page](#an-app-made-on-an-earlier-setup-page).
On an installation that has not approved Commit statuses, the adapter reads check runs
alone: a failed commit status sends no event there, the adapter sends no
`change.checks_passed`, and it logs once a day that the permission is missing.

The adapter reads the log of a failed check with the permission Actions: read, in a token
for that alone. On an installation that has not approved Actions, events have no logs.

The adapter records an event as sent only once Qory Apiary takes it. Until then:

- If Qory Apiary does not support work item events yet, its endpoint returns 404. The
  adapter drops the event, and logs at most once a day that Qory Apiary does not support
  work item events yet. After Qory Apiary is upgraded, the next periodic check sends what
  Qory Apiary missed: each condition that holds, the end of each condition that Qory
  Apiary has open, and each comment made after the newest comment that Qory Apiary took.
- If Qory Apiary cannot be reached, or returns a failure that may pass, such as a 5xx
  status, the adapter sends the event again, with waits from 2 seconds that double to 5
  minutes. It drops the event when a try fails 24 hours after the event was queued, and
  the next periodic check sends it again. While Qory Apiary reports the connection as
  suspended, the adapter sends the event again with no 24-hour limit. Events that wait
  are kept across a restart of `qory-github-server serve`.
- If Qory Apiary returns an error that says the event is not valid, such as 400, the
  adapter drops the event, and the log has its kind and key. The adapter does not send
  an event with the same key again, so a comment in such an event is not sent again.

### Events about the pull requests of people

`qory-github-server serve` also watches each pull request that a person opened in a
repository that Qory Apiary links, once Qory Apiary took the pull request in changes seen
(see [Pull requests in Qory Apiary](#pull-requests-in-qory-apiary)). It sends the events
`change.conflicted`, `change.out_of_date`, `change.checks_failed`,
`change.checks_running`, `change.checks_passed`, `change.accepted`, `change.closed`,
`change.handed_over` and `change.review_commented` for such a pull request, by the rules,
keys and summaries of
[Events about the pull requests of a change request](#events-about-the-pull-requests-of-a-change-request).
It differs from a pull request of a change request in five ways:

- The event names the pull request by `change_ref`: the repository's collection and the
  pull request's number, such as `#34`. Qory Apiary returns 204 and changes nothing for
  a pull request that it does not hold.
- The adapter sends no `change.base_failed` for a base branch that only people's pull
  requests go into.
- The adapter sends only the comments and reviews made after Qory Apiary took the pull
  request in changes seen.
- A push to the base branch does not read each person's pull request into it again. The
  adapter reads a person's pull request again when GitHub sends a webhook about the pull
  request or about the checks on its newest commit, and at each periodic check. When
  GitHub has not yet worked out whether the pull request has merge conflicts, the
  periodic check reads it once more 10 seconds later; it does not read it again after
  10 seconds, 30 seconds and so on, as it does for a pull request of a change request.
- The adapter never writes to a person's pull request.

A pull request that the App opened is watched as a pull request of a change request
only, so the events of one pull request are never sent under both subjects.

At each periodic check the adapter reads, for each open pull request of a person:

- nothing more for the pull request itself, which the listing of changes seen read, or
  1 request when that listing failed;
- 1 request for how far it is behind its base branch, only when its newest commit or
  the base branch's newest commit changed since the last time the adapter read it;
- 1 request for its check runs, and 1 more for its commit statuses on an installation
  that approved Commit statuses, each with one more request for each further 100
  check runs or statuses;
- 3 requests for its comments and reviews, each with one more request for each
  further 100;
- 1 more request for the pull request, 10 seconds later, when GitHub had not yet worked
  out whether it has merge conflicts.

The adapter also reads, once per repository, its name, and once per base branch, its
newest commit. A pull request that a run opened costs what it cost before: 1 request
for the pull request, 1 for how far it is behind, 2 for its checks and 3 for its
comments and reviews.

### Token expiry

GitHub's installation tokens expire after an hour. The gateway calls `credential` again
five minutes before `expires_at`, and after a `401`, at most once every 30 seconds. The
hosts and paths stay the same; only the token changes.

## Limits

- One owner per run: an installation token belongs to one account.
- github.com only; GitHub Enterprise Server is not supported.
- Paths are compared as spelled. Write repositories in the policy exactly as the remotes
  and API calls spell them (`acme/lib`, not `ACME/lib`).
- The argument is refused when a name is `.` or `..` or ends in `.git`, when it names two
  owners, or when it lists a repository twice.
- Git LFS objects are served from other hosts through signed URLs; allow those hosts in
  the policy.
- No redirect from GitHub's API is followed, so the App's token goes nowhere else. A
  repository that moved or was renamed is refused; name its new owner/name in the
  policy's credential argument.
- Errors are one line on standard error and never contain the token or the key.

## Development

```sh
mise install                    # Go 1.27.5
go build ./cmd/qory-github
go test ./...
```

[CONTRIBUTING.md](CONTRIBUTING.md) has the full checks and the release process. The
integration contract is in
[qoryai/integrations](https://github.com/qoryai/integrations/tree/v0.3.0/contracts/integration/v1).

## Licence

Apache License 2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). *Qory* is a trademark of
8wonders GmbH.
