package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/Deivisan/OpenBot-Server/go/internal/push"
	"github.com/Deivisan/OpenBot-Server/go/internal/remote"
)

// newPushWithAccount builds the push service with the relay wired to
// the account client's machine token. The relay (CentralRelay) sends
// every notification through CentralAuth with the host machine token;
// without an account client the send fails honestly with "machine token
// unavailable", exactly as newPush does today.
//
// Wiring (coordinator, in daemon.New — daemon.go is not touched by this
// lane): replace the `newPush(userData, d.logf)` call with
// `newPushWithAccount(userData, d.logf, cfg.Account)` and delete newPush.
// cfg.Account is remote.Account, which carries MachineToken.
func newPushWithAccount(userData string, logf func(string, ...any), acc remote.Account, lastUseElsewhere func(memberID, sessionID string) (int64, bool), rulesGate push.RulesGate) (*push.Service, error) {
	relay := &push.CentralRelay{
		BaseURL: os.Getenv("OPENBOT_CENTRAL_RELAY_URL"),
		MachineToken: func(ctx context.Context, hostID string) (string, error) {
			if acc == nil {
				return "", errors.New("push: machine token unavailable (no account client yet)")
			}
			return acc.MachineToken(ctx)
		},
	}
	svc, err := push.New(push.Options{
		Store: push.NewFileStore(filepath.Join(userData, push.PushFileName)),
		Send:  relay,
		// HostID is the id the relay URL is built from
		// (/v2/remote/hosts/{hostId}/...). The account client owns it;
		// without an account there is no host id either.
		HostID: func() string {
			if acc == nil {
				return ""
			}
			return acc.HostID()
		},
		LastUseElsewhere: lastUseElsewhere,
		Logger:           pushLogger{logf: logf},
		Rules:            rulesGate,
	})
	if err != nil {
		return nil, err
	}
	svc.Start()
	return svc, nil
}
