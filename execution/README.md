# Execution package

Import `github.com/petermukha/commandsmanager-runner/execution` to run a script the caller has already authorized. Use `Shells` to discover available system shells and `Prepare` to resolve the shell and working directory before requesting consent. Bind consent to the exact script and settings, then revalidate them before launch. The package does not store approvals or settings. The Runner service maintains its own local approval and start-permit checks and runs on Linux.

| Behavior | Linux and macOS | Windows |
| --- | --- | --- |
| System shells | `/bin/sh` and `/bin/bash` when available. Bash starts without profile or rc files. | Windows PowerShell from the system directory, in non-interactive mode without profiles. |
| Script delivery | The shell reads the original UTF-8 bytes from `/dev/fd/3`. Standard input stays at the null device. | PowerShell receives a base64-encoded UTF-16LE command and starts with standard input at the null device. |
| Quoting and line endings | Script text bypasses OS argument quoting and is parsed as a shell file. Line endings pass through unchanged. Use LF for portable POSIX shell scripts. | Encoding preserves multiline scripts, quotes, Unicode and CRLF. PowerShell applies its own syntax. |
| Environment | A nil environment inherits the caller's environment. An explicit slice replaces it. Both modes remove `ENV` and `BASH_ENV`. | A nil environment inherits the caller's environment. An explicit slice replaces it, with Go supplying `SYSTEMROOT` if omitted. |
| Cleanup | The shell starts in a new session. Cleanup kills its process group, including on normal shell exit. A descendant that changes process group or session can escape. | The shell starts suspended and is assigned to a Job Object before it can run. Closing the job terminates its processes, including on normal shell exit. If job assignment fails, the shell is never resumed. |

The working directory must be absolute and accessible. Preparation resolves symlinks before the caller displays or binds the directory. Children run with the caller's privileges. Process cleanup provides lifecycle control while scripts retain the user's filesystem and network access.

Call `StartBefore` when authorization has a launch deadline. On Unix the deadline is checked before spawn and again before script handoff. On Windows it is checked before spawn and again immediately before resuming the suspended shell. The execution timeout and context remain in effect after launch. A successful wait reports exit code zero; a nonzero shell exit reports failure with its code. Cancellation and timeout have distinct statuses. Cleanup and output draining have bounded waits.

Output snapshots collect stdout and stderr separately under one raw-byte budget. Truncated output may end mid-character. Invalid UTF-8 bytes are displayed with replacement characters. The Windows wrapper sets the console encoding to UTF-8. PowerShell diagnostics can still include its native CLIXML formatting.

## Moving from shell arguments

Switching from Unix `sh -c` or `bash -c` to file-descriptor delivery changes script identity. Code that checks `$0`, uses Bash's `BASH_SOURCE`, or assumes how the shell parses a command string should be verified before reuse. Ordinary quoting, multiline scripts and here-documents are handled by the selected shell. The package preserves script bytes, including CRLF.

Unix script text is omitted from the shell argument list. Windows encoded commands remain readable by anyone who can inspect the process command line, and Windows command-line length limits still apply. The limit includes the encoding overhead.

## Native verification

Run `go test -count=1 ./execution` on each supported OS. The Windows tests exercise Job Object assignment before resume, launch expiry, Unicode and CRLF, working directory and environment, stream limits, and child termination after normal exit, cancellation and timeout. The Unix tests exercise independent streams, shell execution and group cleanup. Run native Windows and macOS tests before adopting a new engine build on those platforms. Cross-building the package and test binaries checks compilation only.
