package goselfupdate

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"
)

// TokenCommandEnv names the command that produces a GitHub credential.
const TokenCommandEnv = "GITHUB_TOKEN_COMMAND"

// DefaultTokenCommand runs when nothing overrides TokenCommandEnv.
//
// Authenticating is the default because the alternative is not "no credential"
// but sixty requests an hour, charged per IP address and shared by every host
// behind one egress. Two machines checking on a timer are enough to hold that
// pool at zero for whole hours, and then every anonymous caller behind the same
// address is refused.
const DefaultTokenCommand = "gh auth token"

// tokenCommandTimeout bounds the helper. gh is a local read, but the variable
// takes an arbitrary command and a password manager can block on a locked vault
// or a touch prompt nobody is there to answer — and the check runs on a timer.
const tokenCommandTimeout = 10 * time.Second

// tokenCommandWaitDelay is how long the kill waits on the helper's children.
// The context kills only the helper itself, and a script such as pass forks
// gpg, which holds the output pipe Output reads until it exits.
const tokenCommandWaitDelay = 2 * time.Second

// tokenFromEnv returns the first of $GITHUB_TOKEN and $GH_TOKEN that is set,
// and the name of the variable that held it.
func tokenFromEnv() (variable, token string) {
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if value := os.Getenv(name); value != "" {
			return name, value
		}
	}
	return "", ""
}

// tokenFromCommand runs $GITHUB_TOKEN_COMMAND, or `gh auth token`.
//
// One lever that both redirects and disables, which is what a switch has to do
// to be worth having. Unset runs the default; set to a command runs that one;
// set to empty runs nothing and the request goes out unauthenticated.
//
//	GITHUB_TOKEN_COMMAND='pass show github/token'
//	GITHUB_TOKEN_COMMAND=''
//
// Named for what it produces rather than for turning something off. A
// NO_GH_TOKEN cannot say "use this other source" and reads as a claim about
// whether one exists rather than an instruction about whether to use one.
//
// Never fails. No such command, a non-zero exit, a binary that is not installed
// — every one degrades to an unauthenticated request, which still works against
// a public repository.
//
// It returns the command line it ran beside the token, so a token GitHub
// rejects is traced to the command that printed it.
func tokenFromCommand() (command, token string) {
	command, ok := os.LookupEnv(TokenCommandEnv)
	if !ok {
		command = DefaultTokenCommand
	}
	argv := splitCommand(command)
	if len(argv) == 0 {
		return command, ""
	}
	binary, err := exec.LookPath(argv[0])
	if err != nil {
		return command, ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), tokenCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, argv[1:]...)
	cmd.WaitDelay = tokenCommandWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return command, ""
	}
	return command, strings.TrimSpace(string(out))
}

// splitCommand splits on whitespace, honoring single and double quotes.
//
// No shell runs the result. `sh -c` would handle quoting for free and is what
// git's credential.helper does, but it also brings pipelines, redirection and
// expansion into a value read on every update check — and pyselfupdate splits
// with shlex and executes directly, so a shell here would make the same
// variable mean different things in two languages.
//
// Quotes are honored rather than skipped because a vault path with a space in
// it is ordinary: `pass show "github/personal token"`.
func splitCommand(command string) []string {
	var (
		argv    []string
		current strings.Builder
		quote   rune
		started bool
	)
	for _, r := range command {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
			started = true
		case quote == 0 && (r == ' ' || r == '\t' || r == '\n'):
			if started {
				argv = append(argv, current.String())
				current.Reset()
				started = false
			}
		default:
			current.WriteRune(r)
			started = true
		}
	}
	if started {
		argv = append(argv, current.String())
	}
	return argv
}
