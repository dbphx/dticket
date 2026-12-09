-- +goose Up
-- The buyer's contact e-mail (profile, ticket mail): typed by the buyer, unverified, NOT unique and never a
-- sign-in. customer.email stays the verified login identifier, written only by the OTP / Google flows (an
-- unverified address there would let its real owner's e-mail OTP sign-in land in someone else's account).
ALTER TABLE customer
  ADD COLUMN contact_email citext,
  ADD CONSTRAINT customer_contact_email_length CHECK (length(contact_email::text) <= 254);

-- Backfill: GO-API-66 (first cut) let PATCH /v1/me write unverified addresses into customer.email. Such an
-- address moves to contact_email, so that its owner's e-mail OTP sign-in cannot land in that account. A row
-- whose only identifier is the e-mail keeps it (customer_has_identifier); none exist in practice, since an
-- e-mail OTP sign-in always verifies the address it creates a row for.
UPDATE customer SET contact_email = COALESCE(contact_email, email), email = NULL, updated_at = now()
  WHERE email IS NOT NULL AND email_verified_at IS NULL AND (phone IS NOT NULL OR google_sub IS NOT NULL);

-- +goose Down
ALTER TABLE customer DROP COLUMN contact_email;
