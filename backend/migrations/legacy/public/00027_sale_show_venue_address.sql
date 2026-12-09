-- +goose Up
-- commerce.sale_show.venue_address is the venue's province name (plan services-split Task 12 fix round 1): catalog's
-- event-state snapshot carries it from now on (catalog.BuildEventState, mail.ProvinceName), and the order.paid
-- snapshot shows it on the ticket e-mail as it did before the split. The rows projected before this change are
-- backfilled here, because ApplyEventState only writes on a new snapshot version. The names are the ones of
-- mail.ProvinceName (migrations TestSaleShowVenueAddressBackfill checks the two lists agree); an unknown code
-- stays NULL, as the snapshot leaves it empty. Runs as the owner: it reads catalog's show and venue.
-- Locks: row locks on the sale_show rows it updates (a projection table; ApplyEventState waits for them).
UPDATE commerce.sale_show ss
   SET venue_address = CASE v.province_code
      WHEN '01' THEN 'Hà Nội'
      WHEN '79' THEN 'TP. Hồ Chí Minh'
      WHEN '48' THEN 'Đà Nẵng'
      WHEN '31' THEN 'Hải Phòng'
      WHEN '92' THEN 'Cần Thơ'
      WHEN '46' THEN 'Huế'
      WHEN '56' THEN 'Khánh Hòa'
      WHEN '75' THEN 'Đồng Nai'
      WHEN '74' THEN 'Bình Dương'
      WHEN '77' THEN 'Bà Rịa - Vũng Tàu'
      WHEN '68' THEN 'Lâm Đồng'
      WHEN '22' THEN 'Quảng Ninh'
    END
  FROM catalog.show s JOIN catalog.venue v ON v.id = s.venue_id
 WHERE s.id = ss.id AND ss.venue_address IS NULL;

-- +goose Down
-- Nothing to undo: the province name is what the next snapshot of the event writes anyway.
SELECT 1;
