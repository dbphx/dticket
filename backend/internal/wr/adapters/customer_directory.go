package adapters

import (
	"context"
	"errors"
)

type CustomerInfo struct{ PhoneVerified, Blocked bool }

type CustomerDirectory interface {
	Get(ctx context.Context, customerID string, claims map[string]any) (CustomerInfo, error)
}

type MockCustomerDirectory struct{}

func (MockCustomerDirectory) Get(_ context.Context, _ string, claims map[string]any) (CustomerInfo, error) {
	pv, _ := claims["phone_verified"].(bool)
	bl, _ := claims["blocked"].(bool)
	return CustomerInfo{PhoneVerified: pv, Blocked: bl}, nil
}

type RealCustomerDirectory struct{}

func (RealCustomerDirectory) Get(context.Context, string, map[string]any) (CustomerInfo, error) {
	// TODO(spec 04): look up the customer table in identity.
	return CustomerInfo{}, errors.New("not implemented: identity customer lookup (spec 04)")
}
