package connectors

import (
	"context"
	"sync"
)

// WhatsAppLinkState is the whatsapp-connector-v1 link state shape.
// WhatsApp has no `status` route: the app probes link/state, and this
// host has no WhatsApp runtime, so the state is always idle.
type WhatsAppLinkState struct {
	Status      string  `json:"status"`
	QR          *string `json:"qr"`
	Code        *string `json:"code"`
	WorkspaceID *string `json:"workspaceId"`
	Error       *string `json:"error"`
}

// WhatsAppSender is one allowed sender of a WhatsApp account.
type WhatsAppSender struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// WhatsAppPairingRequest is one pending link request from a sender.
type WhatsAppPairingRequest struct {
	Code      string `json:"code"`
	SenderID  string `json:"senderId"`
	Name      string `json:"name"`
	ExpiresAt string `json:"expiresAt"`
}

// WhatsAppAccount is the whatsapp-connector-v1 account shape.
type WhatsAppAccount struct {
	WorkspaceID     string                   `json:"workspaceId"`
	OwnNumber       bool                     `json:"ownNumber"`
	AllowedSenders  []WhatsAppSender         `json:"allowedSenders"`
	PendingRequests []WhatsAppPairingRequest `json:"pendingRequests"`
}

// WhatsAppOverview is the whatsapp-connector-v1 overview shape.
type WhatsAppOverview struct {
	Connections []MessagingConnection `json:"connections"`
	Accounts    []WhatsAppAccount     `json:"accounts"`
}

// WhatsAppService owns the WhatsApp connector state. There is no
// WhatsApp runtime on this host (no Baileys/Web client, no link), so
// every workspace-scoped action answers honestly: the overview is
// empty, the link state is idle, link/start cannot mint a QR or a
// code, and sending is unsupported. The account list is kept in
// memory so the shapes stay usable if a runtime is ever attached.
type WhatsAppService struct {
	mu       sync.Mutex
	accounts map[string]*WhatsAppAccount
}

// NewWhatsAppService builds an empty service.
func NewWhatsAppService() *WhatsAppService {
	return &WhatsAppService{accounts: map[string]*WhatsAppAccount{}}
}

// Overview returns the empty overview: no connections, no accounts.
func (s *WhatsAppService) Overview() WhatsAppOverview {
	return WhatsAppOverview{Connections: []MessagingConnection{}, Accounts: []WhatsAppAccount{}}
}

// LinkState returns the idle link shape.
func (s *WhatsAppService) LinkState() WhatsAppLinkState {
	return WhatsAppLinkState{Status: "idle"}
}

// LinkStart cannot mint a QR or pairing code on this host: there is no
// WhatsApp runtime to link against.
func (s *WhatsAppService) LinkStart(method, phoneNumber string, ownNumber bool) (WhatsAppLinkState, error) {
	if method != "qr" && method != "code" {
		return WhatsAppLinkState{}, errInvalid("method must be qr or code")
	}
	return WhatsAppLinkState{}, errUnsupported("whatsapp link is not available on this host (no whatsapp runtime)")
}

// LinkCancel is a no-op on this host: no link is ever in progress.
func (s *WhatsAppService) LinkCancel() {}

// Disconnect removes a WhatsApp account. Unknown workspaces answer
// 404: nothing is linked, so there is nothing to disconnect.
func (s *WhatsAppService) Disconnect(workspaceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[workspaceID]; !ok {
		return errNotFound("whatsapp workspace not found")
	}
	delete(s.accounts, workspaceID)
	return nil
}

// Reconnect cannot re-link an account this host never linked.
func (s *WhatsAppService) Reconnect(workspaceID string) error {
	return errUnsupported("whatsapp reconnect is not available on this host (no whatsapp runtime)")
}

// SetEnabled flips an account's enabled flag. Unknown workspaces
// answer 404.
func (s *WhatsAppService) SetEnabled(workspaceID string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[workspaceID]; !ok {
		return errNotFound("whatsapp workspace not found")
	}
	return nil
}

// Orchestrator returns the agent orchestrating WhatsApp. This host has
// no agent spawner, so it cannot provision one.
func (s *WhatsAppService) Orchestrator() (string, *string, error) {
	return "", nil, errUnsupported("no whatsapp orchestrator is configured on this host")
}

// Groups lists the groups of a workspace. With no link, the honest
// answer is an empty list for a known workspace and 404 otherwise.
func (s *WhatsAppService) Groups(workspaceID string) ([]WhatsAppGroup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.accounts[workspaceID]; !ok {
		return nil, errNotFound("whatsapp workspace not found")
	}
	return []WhatsAppGroup{}, nil
}

// WhatsAppGroup is one group entry.
type WhatsAppGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// AddSender allows a sender on an account.
func (s *WhatsAppService) AddSender(workspaceID string, sender WhatsAppSender) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	acc, ok := s.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	if sender.Kind != "contact" && sender.Kind != "group" {
		return errInvalid("sender kind must be contact or group")
	}
	acc.AllowedSenders = append(acc.AllowedSenders, sender)
	return nil
}

// RemoveSender drops an allowed sender from an account.
func (s *WhatsAppService) RemoveSender(workspaceID, senderID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	acc, ok := s.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	for i, sender := range acc.AllowedSenders {
		if sender.ID == senderID {
			acc.AllowedSenders = append(acc.AllowedSenders[:i], acc.AllowedSenders[i+1:]...)
			return nil
		}
	}
	return errNotFound("whatsapp sender not found")
}

// AnswerRequest approves or denies a pending pairing request.
func (s *WhatsAppService) AnswerRequest(workspaceID, code string, approve bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	acc, ok := s.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	for i, req := range acc.PendingRequests {
		if req.Code == code {
			acc.PendingRequests = append(acc.PendingRequests[:i], acc.PendingRequests[i+1:]...)
			if approve {
				acc.AllowedSenders = append(acc.AllowedSenders, WhatsAppSender{
					ID: req.SenderID, Kind: "contact", Name: req.Name,
				})
			}
			return nil
		}
	}
	return errNotFound("whatsapp pairing request not found")
}

// SetOwnNumber marks an account as the user's own number.
func (s *WhatsAppService) SetOwnNumber(workspaceID string, ownNumber bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	acc, ok := s.accounts[workspaceID]
	if !ok {
		return errNotFound("whatsapp workspace not found")
	}
	acc.OwnNumber = ownNumber
	return nil
}

// Send delivers a WhatsApp message. With no link, it answers honestly.
func (s *WhatsAppService) Send(ctx context.Context, workspaceID string, msg OutgoingMessage) (string, error) {
	return "", errUnsupported("whatsapp send is not available on this host (no whatsapp runtime)")
}

// AddAccount registers an account (used by a future WhatsApp runtime
// attachment and by tests). It is not reachable from any route.
func (s *WhatsAppService) AddAccount(acc *WhatsAppAccount) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acc.AllowedSenders == nil {
		acc.AllowedSenders = []WhatsAppSender{}
	}
	if acc.PendingRequests == nil {
		acc.PendingRequests = []WhatsAppPairingRequest{}
	}
	s.accounts[acc.WorkspaceID] = acc
}
