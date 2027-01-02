package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/parent"
)

var errServeNotRunning = errors.New("op serve is not running")

const parentStatusTimeout = 2 * time.Second

func (r *runner) runParent(ctx context.Context, args []string) error {
	usage := func() {
		fmt.Fprintln(r.options.Stdout, `Usage: op parent status
       op parent set-credential

status shows this machine's instance ID, which muxplane needs to enroll it, and
the connection op serve has to muxplane (server.parent.url).
set-credential reads this machine's credential from standard input and stores
it in server.parent.credentialFile. A running op serve uses it within seconds.`)
	}
	if len(args) == 0 {
		return usageError("parent requires a subcommand; run 'op parent --help' for usage")
	}
	switch args[0] {
	case "-h", "--help":
		usage()
		return errHelp
	case "status":
		if err := noArguments("parent status", args[1:], usage); err != nil {
			return err
		}
		instanceID, err := stateInstanceID(r.config.Server.State.InstanceID)
		if err != nil {
			return domain.NewError(domain.ErrorCodeConfig, "cli.parent", "read instance ID: "+err.Error(), err)
		}
		fmt.Fprintf(r.options.Stdout, "instance ID: %s\n", instanceID)
		if r.config.Server.Parent.URL == "" {
			fmt.Fprintln(r.options.Stdout, "muxplane: not configured (server.parent.url is empty)")
			return nil
		}
		r.reportParentStatus(ctx)
		return nil
	case "set-credential":
		// A credential given as an argument would be visible in the process
		// list, so none is accepted.
		if err := noArguments("parent set-credential", args[1:], usage); err != nil {
			return err
		}
		return r.setParentCredential()
	default:
		return usageError("unknown parent subcommand %q", args[0])
	}
}

func (r *runner) setParentCredential() error {
	path := r.config.Server.Parent.CredentialFile
	if path == "" {
		return domain.FieldError(domain.ErrorCodeConfig, "cli.parent", "server.parent.credentialFile", "must not be empty")
	}
	credential, err := r.readSecret("muxplane credential: ")
	if err != nil {
		return domain.NewError(domain.ErrorCodeInvalidArgument, "cli.parent", "read credential: "+err.Error(), err)
	}
	if err := parent.WriteCredential(path, credential); err != nil {
		return domain.ResourceError(domain.ErrorCodeConfig, "cli.parent", path, "store credential: "+err.Error(), err)
	}
	fmt.Fprintf(r.options.Stdout, "Stored the credential in %s.\n", path)
	if r.config.Server.Parent.URL == "" {
		fmt.Fprintln(r.options.Stdout, "Set server.parent.url to muxplane's address, then run op restart.")
	}
	return nil
}

// readSecret reads standard input, without echo when it is a terminal.
func (r *runner) readSecret(prompt string) (string, error) {
	if file, ok := r.options.Stdin.(*os.File); ok && term.IsTerminal(file.Fd()) {
		fmt.Fprint(r.options.Stderr, prompt)
		data, err := term.ReadPassword(file.Fd())
		fmt.Fprintln(r.options.Stderr)
		return string(data), err
	}
	data, err := io.ReadAll(io.LimitReader(r.options.Stdin, 64<<10))
	return string(data), err
}

// reportParentStatus prints the connection's state for op serve --check and
// op parent status. It asks the running server, because a second connection
// from here would replace that server's.
func (r *runner) reportParentStatus(ctx context.Context) {
	if r.config.Server.Parent.URL == "" {
		return
	}
	status, err := r.fetchParentStatus(ctx)
	if err != nil {
		state := "state unknown"
		if errors.Is(err, errServeNotRunning) {
			state = "not connected"
		}
		fmt.Fprintf(r.options.Stdout, "muxplane %s: %s; %v\n", r.config.Server.Parent.URL, state, err)
		if _, err := parent.ReadCredential(r.config.Server.Parent.CredentialFile); err != nil {
			fmt.Fprintf(r.options.Stdout, "muxplane credential: %v\n", err)
		}
		return
	}
	if status.State == parent.StateDisabled {
		fmt.Fprintf(r.options.Stdout, "muxplane %s: the running op serve predates this setting; run op restart\n", r.config.Server.Parent.URL)
		return
	}
	line := fmt.Sprintf("muxplane %s: %s", status.URL, status.State)
	if status.ConnectedSince != nil {
		line += " since " + status.ConnectedSince.Local().Format("2006-01-02 15:04:05")
	}
	if status.Detail != "" {
		line += "; " + status.Detail
	}
	fmt.Fprintln(r.options.Stdout, line)
	if status.State == parent.StateConnected && status.Bulk != parent.StateConnected {
		fmt.Fprintf(r.options.Stdout, "muxplane copies: %s; %s\n", status.Bulk, status.BulkDetail)
	}
}

func (r *runner) fetchParentStatus(ctx context.Context) (parent.Status, error) {
	// OP_REMOTE_URL may name another machine, so only the local listener is
	// used here.
	token, err := r.apiToken()
	if err != nil {
		return parent.Status{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, parentStatusTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.localServerURL()+"/v1/parent", nil)
	if err != nil {
		return parent.Status{}, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := r.options.HTTPClient.Do(request)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return parent.Status{}, errServeNotRunning
	}
	if err != nil {
		return parent.Status{}, fmt.Errorf("ask op serve: %w", err)
	}
	defer response.Body.Close()
	var status parent.Status
	if response.StatusCode == http.StatusNotFound {
		return status, nil
	}
	if response.StatusCode != http.StatusOK {
		return status, fmt.Errorf("op serve answered HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&status); err != nil {
		return parent.Status{}, errors.New("op serve sent an unreadable answer")
	}
	return status, nil
}

// pollParentStatus keeps the state of another process's connection for a
// dashboard, which cannot wait for a request while drawing.
func (r *runner) pollParentStatus(ctx context.Context) func() parent.Status {
	var mu sync.Mutex
	current := parent.Status{State: parent.StateConnecting, Detail: "asking op serve"}
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			status, err := r.fetchParentStatus(ctx)
			if err != nil {
				status = parent.Status{State: parent.StateError, Detail: "state unknown: " + err.Error()}
				if errors.Is(err, errServeNotRunning) {
					status.Detail = err.Error()
				}
			} else if status.State == parent.StateDisabled {
				status = parent.Status{State: parent.StateError, Detail: "run op restart to connect"}
			}
			mu.Lock()
			current = status
			mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() parent.Status {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
}
