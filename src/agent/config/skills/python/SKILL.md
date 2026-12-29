---
name: python
description: "Use before installing Python packages or running a package's command-line tool on the Aico Link controller."
metadata:
  preferred_model: primary
  allowed_tools: [skill_read, shell]
---

# Python on Aico Link

Run Python with `/usr/bin/python3`. Prefer the standard library and packages that
are already installed; install a package only when neither covers the task.

## Install a package

1. **Check storage first.** Read `/run/agent/storage_level`.
   - If it reports anything other than `normal`, do not install. The storage
     monitor's level takes precedence over your own reading of free space. Use
     the standard library if it covers the task; otherwise tell the user that
     storage is low and the package was not installed.
   - If the level is `normal` or the file is missing, check the free space on
     `/userdata` and do not install when it is visibly low.
2. **Install one exact top-level version, wheels only:**

   ```bash
   /usr/bin/python3 -m pip install --only-binary=:all: 'NAME==VERSION'
   ```

3. **Verify with a shell timeout of at least 120 seconds:**

   ```bash
   /usr/bin/python3 -m pip check
   ```

   If it times out, retry once with a longer bounded timeout. Do not claim the
   installation succeeded unless `pip check` completes successfully.

Never self-upgrade the firmware-provided `pip`, `setuptools`, or `wheel`, even
when pip prints an upgrade notice.

## Run a package CLI

Package commands are not on the global `PATH`. Append the user-base `bin`
directory only for the invocation that needs it:

```bash
PATH="$PATH:$PYTHONUSERBASE/bin" package-command
```

## Recover from failures

- Inspect the error before retrying. Retry only with a compatible exact version,
  and avoid unbounded retries.
- Report native or system-library failures. Do not install system packages.
