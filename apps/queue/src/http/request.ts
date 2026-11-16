import { isIP } from 'node:net';
import type { FastifyRequest } from 'fastify';
import { AuthError } from '../adapters/access-token.js';
import type { AccessTokenVerifier } from '../adapters/access-token.js';

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

export interface Caller {
  cid: string;
  claims: Record<string, unknown>;
  ip: string | null;
  deviceHash: string | null;
}

const header = (req: FastifyRequest, name: string): string | undefined => {
  const v = req.headers[name];
  return Array.isArray(v) ? v[0] : v;
};

/**
 * The caller's IP: CloudFront-Viewer-Address ("ip:port") when trusted, else req.ip, which Fastify derives
 * from X-Forwarded-For only as far as `trustProxy` allows (a client cannot spoof it). null unless it is
 * an IP (the PG column is inet).
 */
export function clientIp(req: FastifyRequest, trustCloudfrontHeader = false): string | null {
  if (trustCloudfrontHeader) {
    const v = header(req, 'cloudfront-viewer-address')?.trim();
    const i = v ? v.lastIndexOf(':') : -1;
    const ip = i > 0 ? v!.slice(0, i) : '';
    if (isIP(ip)) return ip;
  }
  const ip = req.ip ?? '';
  return isIP(ip) ? ip : null;
}

export function deviceHash(req: FastifyRequest): string | null {
  const v = header(req, 'x-device-hash')?.trim();
  return v ? v.slice(0, 128) : null;
}

export function cookie(req: FastifyRequest, name: string): string | undefined {
  const raw = header(req, 'cookie');
  if (!raw) return undefined;
  for (const part of raw.split(';')) {
    const i = part.indexOf('=');
    if (i > 0 && part.slice(0, i).trim() === name) return part.slice(i + 1).trim();
  }
  return undefined;
}

/** Spec 06 §7: every route but /status and jwks needs an identity access token whose sub is a customer id. */
export async function authenticate(
  verifier: AccessTokenVerifier, req: FastifyRequest, opts: { trustCloudfrontHeader?: boolean } = {},
): Promise<Caller> {
  const { customerId, claims } = await verifier.verify(header(req, 'authorization') ?? '');
  if (!UUID.test(customerId)) throw new AuthError('token subject is not a customer id');
  return { cid: customerId.toLowerCase(), claims, ip: clientIp(req, opts.trustCloudfrontHeader), deviceHash: deviceHash(req) };
}

export const ticketCookie = (ticket: string) => `dt_wrt=${ticket}; Secure; SameSite=Lax; Path=/wr`;
export const admissionCookie = (jwt: string, maxAgeS: number) =>
  `dt_wr=${jwt}; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=${Math.max(0, Math.floor(maxAgeS))}`;
