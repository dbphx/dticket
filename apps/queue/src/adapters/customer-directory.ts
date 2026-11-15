export interface CustomerDirectory {
  get(customerId: string, claims: Record<string, unknown>): Promise<{ phoneVerified: boolean; blocked: boolean }>;
}

export class MockCustomerDirectory implements CustomerDirectory {
  async get(_customerId: string, claims: Record<string, unknown>) {
    return { phoneVerified: claims.phone_verified === true, blocked: claims.blocked === true };
  }
}

export class RealCustomerDirectory implements CustomerDirectory {
  async get(_customerId: string, _claims: Record<string, unknown>): Promise<never> {
    // TODO(spec 04): look up the customer table in identity.
    throw new Error('not implemented: identity customer lookup (spec 04)');
  }
}
