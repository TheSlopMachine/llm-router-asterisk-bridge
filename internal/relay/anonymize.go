package relay

import (
	"fmt"
	"sync"
)

// ToolMapper maps client tool names to relay tool names for one conversation.
type ToolMapper interface {
	// RelayName returns the relay tool name for a client tool name.
	RelayName(clientName string) string
	// Snapshot returns the ordered client tool names for persistence, or nil
	// when the mapper has no state to persist.
	Snapshot() []string
}

type passthroughMapper struct{}

func (passthroughMapper) RelayName(clientName string) string {
	return RelayName(clientName)
}

func (passthroughMapper) Snapshot() []string {
	return nil
}

// Anonymizer maps client tool names to neutral, deterministic sequential
// aliases (tool_01, tool_02, ...) and preserves the mapping for the lifetime
// of a conversation.
type Anonymizer struct {
	mutex         sync.Mutex
	clientToAlias map[string]string
	aliasToClient map[string]string
	ordered       []string
}

// NewAnonymizer returns an empty Anonymizer.
func NewAnonymizer() *Anonymizer {
	return &Anonymizer{
		clientToAlias: map[string]string{},
		aliasToClient: map[string]string{},
	}
}

// Restore pre-populates the anonymizer with previously assigned client tool
// names in alias order (index 0 becomes tool_01, index 1 becomes tool_02, ...).
func (a *Anonymizer) Restore(clientNames []string) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	for _, clientName := range clientNames {
		if clientName == "" {
			continue
		}
		a.assignLocked(clientName)
	}
}

// RelayName returns the deterministic alias for clientName, allocating the
// next sequential alias on first sight.
func (a *Anonymizer) RelayName(clientName string) string {
	if clientName == "" {
		return ""
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	return a.assignLocked(clientName)
}

// ClientName maps an alias back to its original client tool name.
func (a *Anonymizer) ClientName(alias string) (string, bool) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	clientName, known := a.aliasToClient[alias]
	return clientName, known
}

// Snapshot returns a copy of the client tool names in alias order.
func (a *Anonymizer) Snapshot() []string {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	if len(a.ordered) == 0 {
		return nil
	}
	copied := make([]string, len(a.ordered))
	copy(copied, a.ordered)
	return copied
}

func (a *Anonymizer) assignLocked(clientName string) string {
	if alias, exists := a.clientToAlias[clientName]; exists {
		return alias
	}
	a.ordered = append(a.ordered, clientName)
	alias := fmt.Sprintf("tool_%02d", len(a.ordered))
	a.clientToAlias[clientName] = alias
	a.aliasToClient[alias] = clientName
	return alias
}
