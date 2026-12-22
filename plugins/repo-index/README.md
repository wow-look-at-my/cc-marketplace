# repo-index

Points you at the repository that already does the job, before you build a second one.

A `UserPromptSubmit` hook matches your prompt against an index of your repositories. Each one that matches is added to the prompt as a link and a line of description. Each repository appears at most once per session.

A person typs nothing in it. Nothing in it can quietly stop being true: rename a repository, retag it, rewrite its description, and the next refresh follows.

## Example

> how do I validate an xsd schema?

```
Repositories that look relevant to this request. Read one before you build
something it already provides. Each repo appears here at most once per session.

- **wow-look-at-my/xml-validator** -- https://github.com/wow-look-at-my/xml-validator
  Strict XML 1.1 validator with optional XSD schema validation. Anything the
  validator does not understand is a hard error ...
```

Ask again in the same session and nothing is added. Ask in a new session and it comes back.

## Inside the repository

When a session creates a file, the plugin compares it with the files of the same type elsewhere in that repository. It names the closest ones, so a session extends what is there and does not build it again.

```
You are creating bashclean/commands.xml. These files elsewhere in this
repository look most like it. Read the closest one now. If it already does
this job, extend it and drop the new file.

- autoallow/rules.xml
```

The write goes through either way.

## Which repositories

By default, the owner of the checkout you work in — its `origin` remote — and, failing that, your own GitHub account. Name owners explicitly in either file to override that:

- `~/.claude/repo-index.json` — every session
- `<project>/.claude/repo-index.json` — that project only

```json
{ "owners": ["wow-look-at-my", "PazerOP"] }
```

That is the whole configuration surface. It names owners, not repositories: what each repository is comes from the repository.

Archived repositories, forks, and repositories that say nothing about themselves are left out.

## Refreshing

The index rebuilds itself once a day, in a separate process, so a prompt never waits on the network. A stale index still suggests. Only a missing one stays quiet. It says so on stderr along with where its report lands.

To rebuild it now, run the hook binary through the plugin's launcher:

```
"$(claude plugin root repo-index)"/scripts/launch cc-marketplace/repo-index --refresh
```

It prints what it indexed and everything it dropped.

Requests go through the `gh` CLI when it is installed. An existing `gh auth login` is then enough. Otherwise it calls the API directly with `GH_TOKEN` or `GITHUB_TOKEN`, and without either it still sees public repositories.

## Limits

A bounded number of repositories are added per prompt. Any beyond that are named on stderr. The cap is never silent.
