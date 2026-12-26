package service

import (
	"context"
	"time"

	"parametron/internal/pdm/model"
)

// GetOperationalMetrics returns the bounded operator observability snapshot.
func (s *Service) GetOperationalMetrics(ctx context.Context) (model.OperationalMetrics, error) {
	metrics, err := s.store.GetOperationalMetrics(ctx, time.Now().UTC())
	if err != nil {
		return model.OperationalMetrics{}, model.NewError("storage_failed", "load operational metrics failed")
	}
	return metrics, nil
}
