package agentrunner

import (
	"errors"
)

type ClientSession interface {
	Login()
	Check()
	Logout()
}
type ClientSessionInitiator func() ClientSession

// Store any provider-specific client.
func (m *AgentRegistry) StoreClients(
	sessionID string,
	client any,
) error {
	if sessionID == "" {
		return errors.New("session ID is required")
	}
	if client == nil {
		return errors.New("client cannot be nil")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.clients[sessionID] = client
	return nil
}

// Retrieve a client as any.
func (m *AgentRegistry) GetClients(
	sessionID string,
) (any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	client, exists := m.clients[sessionID]
	if !exists {
		return nil, errors.New("client not found")
	}

	return client, nil
}

// Remove a client when its session ends.
func (m *AgentRegistry) DeleteClients(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.clients, sessionID)
}
