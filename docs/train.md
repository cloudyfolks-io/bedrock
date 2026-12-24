# Merge train

A train merges many branches, proves them with one CI run and lands them as one pull request. `hack/train.py` does that. Only the lead runs it, from a clean worktree of this repository.

The script needs `git`, `gh` and a command that runs a program on the build server with a copy of the repository. That command is `hack/slot.sh`. `TRAIN_REMOTE` names another one.

## Build

```bash
hack/train.py build <id> <branch>...
```

- The script merges the branches into `integration/<id>` from `origin/main`, in the order of the arguments. A branch that another member is stacked on comes first.
- It works in a temporary worktree next to the current one. The current checkout does not change.
- A branch with a conflict is left out and named. So is every branch that is stacked on it. The merge drivers of `.gitattributes` solve the conflicts in generated files, catalogues and docs.
- `hack/regen.sh` then runs on the build server. The script brings the generated files back and commits them.
- The preflight runs on the build server: `go build`, `go vet`, `gofmt`, the tests of the changed packages and of `internal/operator`, `internal/cli` and `internal/release`, and the panel tests when `ui/` changed. A failure names the branches that changed the file or the package.

`integration/<id>` is not on GitHub yet. A second `build` with the same id starts again: it cancels every unfinished run on the branches of the train and removes its prefix branches.

## Run

```bash
hack/train.py run <id>
```

The script pushes `integration/<id>`, starts all of `ci.yml` on it and waits. It needs a passed preflight and an `origin/main` that has not moved since the build.

A green run counts only when it ran every job. `source-tree` is the exception: it runs on pull requests only. A run of named shards that was started by hand on `integration/<id>` is refused, and the next `run` starts all jobs.

A failed job that is not a shard shows the end of its log and the branches that changed the named files.

A failed shard is searched. The script first names the suspects: the branches that changed the area of the shard. Then it starts the shard again on the same tree and on prefixes of the merge list. Each prefix is a branch `integration/<id>-p<k>` with the first `k` branches. The range narrows until it names one branch.

A prefix that fails at another step than the whole train, or before any step, gives no verdict and runs again. A prefix in which the shard has no steps, or not yet the failed step, does not run: it says nothing about the branches in it.

The search ends with one of these answers:

- A branch breaks the shard. The shard passes with the branches before it, so the cause can also be an interaction with one of them. Read the diff. When the shorter prefix ran only once, the answer says so: a flake there names the wrong branch.
- The shard cannot run without the branch that adds it or its failed step. The cause is that branch or one before it. The answer lists them all. Run the shard by hand to tell them apart.
- The shard is flaky: it passed on the same tree. A green run is still needed. `gh run rerun <run id> --failed`, then `hack/train.py run <id>`, reads the same run again.
- The shard failed beside other shards and passed alone. It is flaky, or a shard before it on the same machine left something behind. Read what the earlier shards of that job change.
- The shard fails on `origin/main` without any branch.
- A search run gave no verdict twice. Look at the run.

The search has at most 4 runs and 20 jobs at once. For 20 branches it needs two rounds, and each takes as long as one shard run.

## Drop

```bash
hack/train.py drop <id> <branch>...
```

This builds the train again without these branches and without the branches that are stacked on them. Then use `run` again.

## Land

```bash
hack/train.py land <id>
```

It lands only when the run of all jobs is green for the exact commit of `integration/<id>` and `origin/main` has not moved. It opens one pull request, merges it, deletes the integration and prefix branches and lists the open pull requests of the members to close. A member that got commits after the build stays open: the script says how many commits did not land.

## State

The state of a train is in `.git/train/<id>.json`. After a lost session, run the same command again: it finds its runs and starts none twice. Only one `train.py` runs at a time.

## Fabric

This script covers only Bedrock. Fabric has no shards, and its end-to-end tests start with a comment on the pull request.
