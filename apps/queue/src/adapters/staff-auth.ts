import { AuthError } from './access-token.js';

export interface StaffRequest { headers: Record<string, string | string[] | undefined> }

export interface StaffAuth {
  verify(req: StaffRequest): Promise<{ staffId: string }>;
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export class MockStaffAuth implements StaffAuth {
  async verify(req: StaffRequest) {
    const h = req.headers['x-dev-staff'];
    if (typeof h !== 'string' || !UUID.test(h)) throw new AuthError('X-Dev-Staff must be a UUID');
    return { staffId: h };
  }
}

export class RealStaffAuth implements StaffAuth {
  async verify(_req: StaffRequest): Promise<never> {
    // TODO(spec 04): staff JWT + step-up 2FA.
    throw new Error('not implemented: staff auth (spec 04)');
  }
}
