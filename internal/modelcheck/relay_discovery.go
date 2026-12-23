package modelcheck

import (
	"context"

	"modelcheck/internal/relayprotocol"
)

func (s *relayService) discoverRelay(ctx context.Context, in relayRequest) (any, error) {
	if in.ConnectionID != 0 {
		connection, err := s.db.loadRelayConnection(in.ConnectionID)
		if err != nil {
			return nil, err
		}
		in.BaseURL, in.Platform = connection.PanelURL, connection.Provider
	}
	return relayprotocol.Probe(ctx, s.oauth.client, in.BaseURL, in.Platform)
}
