# GitHub

[GitHub](https://github.com/) is a developer platform that allows developers to create, store, manage and share their code.

ingestr supports GitHub as a source.

## URI format

The URI format for GitHub is as follows:

```plaintext
github://?access_token=<access_token>&owner=<owner>&repo=<repo>
```

URI parameters:

- `access_token` (required for `issues`, `pull_requests`, `pull_request_commits` and `stargazers`): Access Token used for authentication with the GitHub API
- `owner` (required for every table except `commits`, `pull_request_commits` and `pull_requests` with a repository list): Refers to the owner of the repository (a user or an organization)
- `repo` (required for every table except `repositories`, `commits`, `pull_request_commits` and `pull_requests`): Refers to the name of the repository, without the owner (e.g. `ingestr`, not `bruin-data/ingestr`). `repo` needs `owner`.

Without `owner`, only `commits`, `pull_request_commits` and `pull_requests` with a repository list can be read, and every entry of the list needs its owner: `commits:<owner>/<repo>` or `commits:<owner>/*` (see [Reading commits from several repositories](#reading-commits-from-several-repositories)). `repositories` needs `owner`; `issues`, `stargazers` and `repo_events` need both `owner` and `repo`.

To ingest the repositories of a user or organization, leave out `repo` and use the `repositories` table (`repo` is ignored for this table):

```sh
ingestr ingest --source-uri 'github://?access_token=ghp_test_1234&owner=max' --source-table 'repositories' --dest-uri duckdb:///github.duckdb --dest-table 'dest.repositories'
```

## Setting up a GitHub Integration

To connect to GitHub, you need to create a Personal Access Token (PAT).

### Step 1: Create a Personal Access Token

1. Log in to [GitHub](https://github.com/)
2. Click your profile picture → **Settings**
3. Scroll down and click **Developer settings** in the left sidebar
4. Click **Personal access tokens** → **Tokens (classic)** or **Fine-grained tokens**

### Option A: Classic Token

1. Click **Generate new token** → **Generate new token (classic)**
2. Enter a note (e.g., "Data Integration")
3. Select an expiration period
4. Select scopes:
   - `repo` - Full access to repositories (for private repos)
   - `public_repo` - Access to public repositories only
5. Click **Generate token**
6. Copy the token immediately (starts with `ghp_`)

### Option B: Fine-grained Token (Recommended)

1. Click **Generate new token** → **Generate new token (fine-grained)**
2. Enter a token name and expiration
3. Under **Repository access**, select the repositories you need
4. Under **Permissions**, set:
   - **Issues**: Read-only (for issues table)
   - **Pull requests**: Read-only (for pull_requests and pull_request_commits tables)
   - **Contents**: Read-only (for commits, pull_request_commits and repo_events)
   - **Metadata**: Read-only (required)
5. Click **Generate token**
6. Copy the token (starts with `github_pat_`)

> **Note**: `issues`, `pull_requests`, `pull_request_commits` and `stargazers` read GitHub's GraphQL API, which needs an access token. `commits`, `repo_events` and `repositories` can read public data without one, but a token is recommended: unauthenticated requests are limited to 60 per hour per IP, authenticated ones to 5,000 per hour.
>
> When GitHub reports that a rate limit is exceeded, ingestr waits for the time GitHub asks for (the `Retry-After` header, or until the limit resets; at least one second and at most one hour) and retries up to 5 times, printing a warning with each wait. For a secondary rate limit without either, it waits one minute and doubles the wait on each retry.

Once you have your access token, let's say your access token is `ghp_test_1234`, the owner is `max`, and the name of the repository is `test_example`. Here is a sample command that will copy the data from GitHub into a DuckDB database:

```sh
ingestr ingest --source-uri 'github://?access_token=ghp_test_1234&owner=max&repo=test_example' --source-table 'issues' --dest-uri duckdb:///github.duckdb --dest-table 'dest.issues'
```

This is a sample command that will copy the data from the GitHub source to DuckDB.

<img alt="github_img" src="../media/github.png" />

## Tables

GitHub source allows ingesting the following sources into separate tables:
| Table           | PK | Inc Key | Inc Strategy | Details                                                                                                                                        |
| --------------- | ----------- | --------------- | ------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- |
| `commits`       | `sha` (single repository) or `repo`, `sha` (list and all modes) | `committed_at` | merge | Retrieves commits on the default branch of one, several or all repositories of `owner` (see [Reading commits from several repositories](#reading-commits-from-several-repositories)), with the repository in `repo`, the default branch in `branch`, and signature verification (`commit.verification`). With `--interval-start`/`--interval-end`, it loads the commits that reached the default branch in the interval; see [Commits](#commits). |
| `issues`        | - | –                | replace               | Retrieves GitHub issues along with their comments and reactions. Full reload on each run.                                        |
| `pull_requests` | `url` (every mode) | `updatedAt` | merge | Retrieves the pull requests of one, several or all repositories of `owner` (see [Reading commits from several repositories](#reading-commits-from-several-repositories)), with the repository in `repo`, and their comments, reactions, labels, reviews (`reviews`, `reviewDecision`), label added and removed events with who made them (`labelEvents`), `mergedBy`, and lines added and deleted (`additions`, `deletions`). Bot authors, reviewers and actors have `__typename` `Bot`. Each list holds at most its first 100 entries. With `--interval-start`/`--interval-end`, it loads the pull requests last updated in the interval. |
| `pull_request_commits` | `repo`, `pr_number`, `sha` | `pr_updated_at` | merge | Retrieves every commit of every pull request (open, closed and merged) of one, several or all repositories of `owner`, including the commits of versions replaced by force pushes, with signature verification. See [Pull request commits](#pull-request-commits). |
| `repo_events`   | `id` | `created_at`     | merge  | Retrieves recent repository events. Appends only new events using `created_at` filter. Only events from the past 30 days allowed. |
| `repositories`  | `id` | –                | replace               | Retrieves the repositories owned by `owner`, including forks and archived repositories. Private repositories are included when the token can see them: the organization's repositories the token has access to, a user's own repositories when `owner` is the token's user, or the repositories a GitHub App installation token was granted. Otherwise only public repositories are returned. `id`, `node_id`, `name`, `full_name`, `owner`, `private`, `fork`, `html_url` and `description` are always present; other fields GitHub returns are added when at least one repository has a value for them. Full reload on each run. |
| `stargazers`    | - | –                | replace               | Retrieves stargazers. Full reload on each run.                                  |


Use these as `--source-table` parameter in the `ingestr ingest` command.

## Commits

With `--interval-start`/`--interval-end`, `commits` loads the commits that reached the default branch during the interval, that is, when they were pushed or merged, not when they were written. A pull request merged in the interval brings all its commits, including ones written days earlier, so `committed_at` can be earlier than `--interval-start`.

GitHub keeps push records from about March 2023, or from the repository's creation if it is newer. Intervals before that are loaded by commit date (`committed_at`) instead.

`branch` is the name of the repository's default branch when the row was loaded. Rows are merged on `sha`, so reloading a commit after the default branch changed updates its `branch`. Existing tables get the column on the next run; rows loaded before stay empty until reloaded.

A fine-grained token needs **Contents: Read-only** for this table. If GitHub refuses a repository's push records, ingestr prints a warning and loads that interval by commit date.

Limitations:

- **Renamed or switched default branch:** push records are read for the current default branch only. Intervals before a rename or switch are loaded from that branch's records, or by commit date before it existed, and the interval with a rename can load the branch's whole history.
- **Force pushes:** commits a force push removed from the default branch stay in the table. If GitHub no longer has a commit the branch pointed to, ingestr prints a warning and loads nothing more for that interval.
- **Backfills:** loading old intervals costs more API requests the further back they are.

## Reading commits from several repositories

`pull_request_commits` and `pull_requests` take the same repository list and modes as `commits` (write `pull_request_commits:<repo>,<owner>/<repo>,<owner>/*` or `pull_requests:<repo>,<owner>/<repo>,<owner>/*`). The primary key of `pull_request_commits` is `repo`, `pr_number`, `sha` in every mode. The primary key of `pull_requests` stays `url` in every mode, so tables created before the `repo` column keep merging without `--full-refresh`; their rows have a NULL `repo` until they are read again. For both tables, a repository found through `<owner>/*` or all mode that GitHub's GraphQL API can't find is skipped with a warning; any other GraphQL error, such as a token without access to pull requests, fails the run.

In all three tables, a repository added to the list later only gets the rows of the interval of the run that first reads it. To load its history, run once with only that repository and an early `--interval-start`.

The `commits` table can read many repositories, of one or several owners, into one table. Which repositories it reads depends on the URI's `repo` and on an optional comma-separated list appended to the table name:

| Mode | Source table | Repositories read | PK |
| ---- | ------------ | ----------------- | -- |
| single | `commits`, URI has `repo` | the URI repository | `sha` |
| list | `commits:<repo>,<owner>/<repo>,<owner>/*,...` | the listed repositories, and every repository of each `<owner>/*` except forks; the list overrides a `repo` in the URI | `repo`, `sha` |
| all | `commits`, URI has `owner` and no `repo` (or an empty `repo=`) | every repository the token can list for `owner` (see `repositories`), except forks; archived repositories are included | `repo`, `sha` |

Every row has a `repo` column with the repository's `owner/name` as GitHub spells it, whatever the casing in the URI or the list. List and all modes use `repo` and `sha` as the primary key, since a commit can appear in more than one repository (e.g. a fork).

In list mode, an entry is one of:

- `<repo>`: a repository of the URI `owner`. Without `owner` in the URI, the run fails before reading anything.
- `<owner>/<repo>`: a repository of any owner.
- `<owner>/*`: every repository of `<owner>` the token can list (as for the `repositories` table), except forks.

Any other form, such as `<owner>/`, `*` or `<owner>/bruin-*`, fails the run before reading anything. Spaces, empty entries and repeated entries are ignored, and names are case-insensitive. Each repository named with `<repo>` or `<owner>/<repo>` is looked up directly, so any repository the token can read works, including a private repository it collaborates on and a renamed repository under its old name. A named fork is read. If a named repository is not found or the token cannot read it, the run fails before any commit is read, naming every such repository. The named repositories are read first, in the order written, then the repositories of each `<owner>/*`, in the order written. A repository that is both named and matched by `<owner>/*` is read once, as a named repository.

For all mode and each `<owner>/*`, ingestr prints how many repositories it reads and how many forks it skips. A repository found this way that GitHub refuses to serve (not found, blocked, or forbidden for a reason other than a rate limit) is skipped with a warning; a named repository or the single-mode repository fails the run instead.

Examples:

Fetch the commits of three repositories, two of them from the URI owner:

```sh
ingestr ingest \
  --source-uri 'github://?access_token=ghp_test_1234&owner=bruin-data' \
  --source-table 'commits:bruin, ingestr, other-org/tool' \
  --dest-uri duckdb:///github.duckdb \
  --dest-table 'dest.commits'
```

Fetch the commits of every repository of `bruin-data` except forks, plus one repository of another owner, with a URI without `owner`:

```sh
ingestr ingest \
  --source-uri 'github://?access_token=ghp_test_1234' \
  --source-table 'commits:bruin-data/*, other-org/tool' \
  --dest-uri duckdb:///github.duckdb \
  --dest-table 'dest.commits'
```

Fetch the commits of every repository of `bruin-data` except forks:

```sh
ingestr ingest \
  --source-uri 'github://?access_token=ghp_test_1234&owner=bruin-data' \
  --source-table 'commits' \
  --dest-uri duckdb:///github.duckdb \
  --dest-table 'dest.commits'
```

Fetch the pull requests updated in the last 7 days in every repository of `bruin-data` except forks:

```sh
ingestr ingest \
  --source-uri 'github://?access_token=ghp_test_1234' \
  --source-table 'pull_requests:bruin-data/*' \
  --interval-start "$(date -u -v-7d +%Y-%m-%dT%H:%M:%SZ)" \
  --interval-end "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --dest-uri duckdb:///github.duckdb \
  --dest-table 'dest.pull_requests'
```

> [!NOTE]
> Set `--dest-table` when the source table lists repositories; otherwise the destination table is named after the whole `commits:...` value.

> [!WARNING]
> Single mode keeps `sha` as the primary key, so existing single-repository tables keep working and get `repo` filled in on their next run. To switch an existing single-repository table to list or all mode, run it once with `--full-refresh`: rows written before the `repo` column existed have no `repo` and would otherwise not match.

## Pull request commits

`pull_request_commits` lists every commit that was part of a pull request, whether the pull request is open, closed or merged. Use it to see the work that never shows up on the default branch: commits combined into one by a squash merge, commits of pull requests closed without merging, and commits removed by a force push. Every row also carries the commit's signature status, so you can check commit signing across all the work done in your repositories, not only what was merged.

There is one row per pull request and commit (`repo`, `pr_number`, `sha`). A commit that is part of several pull requests appears once in each.

What you get:

- **Every commit of a pull request**, including very large pull requests. GitHub's own pull request page shows at most 250 commits; this table has all of them.
- **Commits replaced by force pushes**: when a branch is force-pushed, the commits that were pushed before and then removed stay in the table, with `replaced_by_force_push = true` and the time of the force push in `replaced_at`.
- **Signature status** of each commit: `verified` and `verification_reason` as GitHub shows them, and `signed_by_github` for commits GitHub signed itself (made in the GitHub web UI or through the API).

Which pull requests a run reads: those last updated between `--interval-start` and `--interval-end`. Any change to a pull request counts as an update: a push, a comment, a label, a merge. To keep the table current, run it on a schedule with a lookback window (for example the last 30 days); a pull request updated after a run's end is picked up by the next run. Without an interval, every pull request of the repository is read. If a pull request changes while it is being read, ingestr reads it again, with a warning, so its rows always describe one consistent state; a pull request is read at most 4 times, and if it is still changing after that, the run fails.

Columns:

| Column | Description |
| ------ | ----------- |
| `repo`, `pr_number`, `sha` | Repository (`owner/name` as GitHub spells it), pull request number and commit SHA |
| `pr_state` | `open`, `closed` (closed without merge) or `merged` |
| `pr_url`, `pr_title`, `pr_author` | Pull request link, title and author login |
| `pr_created_at`, `pr_updated_at`, `pr_closed_at`, `pr_merged_at` | Pull request timestamps |
| `base_ref`, `head_ref` | Branch the pull request targets, branch it comes from |
| `head_repo` | Repository the head branch lives in (a fork for fork pull requests); empty when the fork was deleted |
| `merge_commit_sha` | The commit GitHub created or used when merging the pull request |
| `commit_url` | Commit page on GitHub, which shows the Verified badge |
| `message` | Commit message |
| `author_name`, `author_email`, `author_login`, `authored_at` | Commit author and the GitHub account linked to them |
| `committer_name`, `committer_email`, `committer_login`, `committed_at` | Committer; commits GitHub itself made (merges or edits in the web UI) have `committer_login = web-flow` |
| `parent_count` | Number of parents (2 or more for merge commits) |
| `verified`, `verification_reason` | Whether GitHub verified the commit's signature, and why (`valid`, `unsigned`, `unknown_key`, ...) |
| `signed_by_github` | The commit was signed by GitHub's own key |
| `replaced_by_force_push`, `replaced_at` | The commit was removed from the pull request by a force push, and when |

Example: read the pull request commits of every repository of `bruin-data` updated in the last 30 days:

```sh
ingestr ingest \
  --source-uri 'github://?access_token=ghp_test_1234' \
  --source-table 'pull_request_commits:bruin-data/*' \
  --interval-start "$(date -u -v-30d +%Y-%m-%dT%H:%M:%SZ)" \
  --interval-end "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --dest-uri duckdb:///github.duckdb \
  --dest-table 'dest.pull_request_commits'
```

Limits:

- A rebase merge puts new copies of the commits on the base branch; this table has the pull request's original commits, not the copies.
- Branches that never had a pull request, and force pushes made before a pull request was opened, are not covered.
- If a pull request's target branch is changed and the pull request is then force-pushed, commits of the old target branch can be marked as replaced, although they were never part of the pull request.
- Commits removed by a force push can be read only as long as GitHub keeps them.
- `author_login` and `committer_login` can be empty for some commits when GitHub doesn't link the email to an account.
- Pull requests with thousands of commits or many force pushes need more GitHub API requests (about one per 100 commits), so a first run over a long history can take a while.
