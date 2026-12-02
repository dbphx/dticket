-- +goose Up
-- GO-API-106: order.paid ends the paid admission (admission revoked_at), so waitingroom.admission.revoked now fires
-- once per paid order. The event carries the admission's expires_at (Revocation.expires_at) so that commerce's
-- wr_revocation projection (commerce 00004) and the guard's PG list keep only the admissions whose token could
-- still be presented; an expired one is refused by its exp anyway. Customer revocations carry none (they last
-- for the session). Same function, one more field.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION waitingroom.emit_revocation() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  q  text;
  ep int;
  admission boolean := TG_TABLE_NAME = 'waiting_room_admission';
BEGIN
  SELECT queue_id, epoch INTO q, ep FROM waitingroom.waiting_room_session WHERE id = NEW.session_id;
  IF q IS NULL THEN
    RETURN NULL;
  END IF;
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', q,
    CASE WHEN admission THEN 'waitingroom.admission.revoked' ELSE 'waitingroom.customer.revoked' END,
    jsonb_strip_nulls(jsonb_build_object(
      'queueId', q, 'sessionId', NEW.session_id::text, 'customerId', NEW.customer_id::text, 'epoch', ep::text,
      'jti', CASE WHEN admission THEN to_jsonb(NEW) ->> 'jti' END,
      'reason', CASE WHEN admission THEN NULL ELSE to_jsonb(NEW) ->> 'reason' END,
      'revokedAt', waitingroom.json_ts(CASE WHEN admission THEN (to_jsonb(NEW) ->> 'revoked_at')::timestamptz
                                            ELSE (to_jsonb(NEW) ->> 'created_at')::timestamptz END),
      'expiresAt', CASE WHEN admission THEN waitingroom.json_ts((to_jsonb(NEW) ->> 'expires_at')::timestamptz) END)));
  RETURN NULL;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION waitingroom.emit_revocation() RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog AS $$
DECLARE
  q  text;
  ep int;
  admission boolean := TG_TABLE_NAME = 'waiting_room_admission';
BEGIN
  SELECT queue_id, epoch INTO q, ep FROM waitingroom.waiting_room_session WHERE id = NEW.session_id;
  IF q IS NULL THEN
    RETURN NULL;
  END IF;
  INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload)
  VALUES (waitingroom.uuid_v7(), 'session', q,
    CASE WHEN admission THEN 'waitingroom.admission.revoked' ELSE 'waitingroom.customer.revoked' END,
    jsonb_strip_nulls(jsonb_build_object(
      'queueId', q, 'sessionId', NEW.session_id::text, 'customerId', NEW.customer_id::text, 'epoch', ep::text,
      'jti', CASE WHEN admission THEN to_jsonb(NEW) ->> 'jti' END,
      'reason', CASE WHEN admission THEN NULL ELSE to_jsonb(NEW) ->> 'reason' END,
      'revokedAt', waitingroom.json_ts(CASE WHEN admission THEN (to_jsonb(NEW) ->> 'revoked_at')::timestamptz
                                            ELSE (to_jsonb(NEW) ->> 'created_at')::timestamptz END))));
  RETURN NULL;
END $$;
-- +goose StatementEnd
