import { z } from 'zod';
import { JwksAccessTokenVerifier, type AccessTokenVerifier } from './access-token.js';
import { MockCustomerDirectory, RealCustomerDirectory, type CustomerDirectory } from './customer-directory.js';
import { MockTurnstileVerifier, RealTurnstileVerifier, type TurnstileVerifier } from './turnstile.js';
import { DevMetrics, RealMetrics, type MetricsProvider } from './metrics.js';
import { MockStaffAuth, RealStaffAuth, type StaffAuth } from './staff-auth.js';

export * from './access-token.js';
export * from './customer-directory.js';
export * from './turnstile.js';
export * from './metrics.js';
export * from './staff-auth.js';
export * from './event-availability.js';
export * from './redis-events.js';

const mode = z.enum(['mock', 'real']).default('mock');
const envSchema = z.object({
  IDENTITY_MODE: mode, TURNSTILE_MODE: mode, METRICS_MODE: mode, STAFF_AUTH_MODE: mode,
  IDENTITY_JWKS_URL: z.string().min(1).default('http://localhost:4010/.well-known/jwks.json'),
  IDENTITY_ISSUER: z.string().optional(),
  IDENTITY_AUDIENCE: z.string().optional(),
  TURNSTILE_SECRET: z.string().optional(),
});

export interface Adapters {
  accessToken: AccessTokenVerifier;
  customers: CustomerDirectory;
  turnstile: TurnstileVerifier;
  metrics: MetricsProvider;
  staffAuth: StaffAuth;
}

/** Picks the mock or real implementation of each adapter by *_MODE env. Defaults to mock. */
export function createAdapters(env: Record<string, string | undefined>): Adapters {
  const e = envSchema.parse(env);
  if (env.NODE_ENV === 'production') {
    const problems: string[] = [];
    for (const k of ['IDENTITY_MODE', 'TURNSTILE_MODE', 'METRICS_MODE', 'STAFF_AUTH_MODE'] as const) {
      if (env[k] === undefined || env[k] === '') problems.push(`${k} is unset`);
      else if (env[k] === 'mock') problems.push(`${k}=mock`);
    }
    if (!env.IDENTITY_JWKS_URL) problems.push('IDENTITY_JWKS_URL is unset');
    if (problems.length) throw new Error(`refusing to start in production with mock/unset adapters: ${problems.join(', ')}`);
  }

  let accessToken: AccessTokenVerifier;
  if (e.IDENTITY_MODE === 'mock') {
    // dev tokens: tools/mock-identity unless IDENTITY_ISSUER / IDENTITY_AUDIENCE name another dev issuer (the Go api identity)
    accessToken = new JwksAccessTokenVerifier(e.IDENTITY_JWKS_URL, { issuer: e.IDENTITY_ISSUER || 'mock-identity', audience: e.IDENTITY_AUDIENCE || 'dticket' });
  } else {
    if (!e.IDENTITY_ISSUER || !e.IDENTITY_AUDIENCE) throw new Error('IDENTITY_ISSUER and IDENTITY_AUDIENCE are required when IDENTITY_MODE=real');
    accessToken = new JwksAccessTokenVerifier(e.IDENTITY_JWKS_URL, { issuer: e.IDENTITY_ISSUER, audience: e.IDENTITY_AUDIENCE });
  }

  let turnstile: TurnstileVerifier;
  if (e.TURNSTILE_MODE === 'mock') turnstile = new MockTurnstileVerifier();
  else {
    if (!e.TURNSTILE_SECRET) throw new Error('TURNSTILE_SECRET is required when TURNSTILE_MODE=real');
    turnstile = new RealTurnstileVerifier(e.TURNSTILE_SECRET);
  }

  return {
    accessToken,
    customers: e.IDENTITY_MODE === 'mock' ? new MockCustomerDirectory() : new RealCustomerDirectory(),
    turnstile,
    metrics: e.METRICS_MODE === 'mock' ? new DevMetrics() : new RealMetrics(),
    staffAuth: e.STAFF_AUTH_MODE === 'mock' ? new MockStaffAuth() : new RealStaffAuth(),
  };
}
