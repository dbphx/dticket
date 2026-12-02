// Shapes shared by the check-in PWA (server contract: backend/internal/checkin, task 5/6 reports). Nothing here
// is PII: a ticket is its code, status, ticket type, zone, seat and its check-in (spec 03 §4.3).

export type TicketStatus = 'VALID' | 'CHECKED_IN' | 'VOID' | 'TRANSFERRED';

export interface TicketRec {
  id: string;
  code: string;
  status: TicketStatus;
  version: number;
  ticketTypeId: string | null;
  ticketTypeNo: number | null;
  ticketTypeName: string | null;
  zoneCode: string | null;
  seatLabel: string | null;
  checkedInAt: string | null;
  checkedInGateName: string | null;
  checkedInDeviceLabel: string | null;
}

export interface GateRec {
  id: string;
  name: string;
  allowedTicketTypeIds: string[];
  allowedZoneCodes: string[];
}

export interface KeyRec {
  kid: number;
  publicKey: string; // raw 32-byte Ed25519 key, unpadded base64url
  status: 'ACTIVE' | 'RETIRED' | 'REVOKED';
}

/** What the device decided (checkin_scan.device_result). */
export type DeviceResult =
  | 'OK' | 'DUPLICATE' | 'INVALID_SIGNATURE' | 'MALFORMED' | 'UNKNOWN_TICKET' | 'VOID'
  | 'TRANSFERRED' | 'STALE_VERSION' | 'KEY_REVOKED' | 'WRONG_SHOW' | 'WRONG_GATE';

/** A scan as POST /v1/checkin/scans takes it (and as the outbox holds it). */
export interface OutScan {
  id: string; // UUIDv7, generated on the device
  ticketId: string | null;
  ticketVersion: number | null;
  rawHash: string | null; // hex SHA-256 of the scanned text
  method: 'QR' | 'MANUAL_CODE';
  direction: 'IN';
  deviceResult: DeviceResult;
  scannedAt: string; // RFC 3339, the device clock corrected by the server offset
  clockOffsetMs: number;
  wasOffline: boolean;
  operatorLabel: string | null;
  gateId: string | null;
}

/** A scan done on this device, kept 24 h for the history list. */
export interface LocalScan {
  id: string;
  at: number; // ms
  ticketId: string | null;
  code: string | null;
  result: DeviceResult;
  method: 'QR' | 'MANUAL_CODE';
}

/** A scan the server refused (REJECTED): never retried, shown to staff. */
export interface RejectedScan {
  id: string;
  at: number;
  reason: string;
  code: string | null;
  scan: OutScan;
}

export interface DeviceInfo {
  token: string;
  deviceId: string;
  label: string;
  showId: string;
  enrolledAt: number;
}

export type ScanResultResponse = { id: string; serverResult: string; conflict: boolean; reason?: string };
