-- +goose Up
-- The buyer's contact e-mail (profile, ticket mail): typed by the buyer, unverified, NOT unique and never a
-- sign-in. customer.email stays the verified login identifier, written only by the OTP / Google flows (an
-- unverified address there would let its real owner's e-mail OTP sign-in land in someone else's account).
ALTER TABLE customer
  ADD COLUMN contact_email citext,
  ADD CONSTRAINT customer_contact_email_length CHECK (length(contact_email::text) <= 254);

-- +goose Down
ALTER TABLE customer DROP COLUMN contact_email;
