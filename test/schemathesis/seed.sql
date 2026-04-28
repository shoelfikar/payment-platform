-- States that the API alone reaches only after a day or by chance: refunds that
-- wait for a decision, and reviews of extra money.
INSERT INTO payments (id, merchant_id, order_reference, amount_idr, status, checkout_token, created_at, expires_at)
SELECT id::uuid, 'fuzz', 'state-' || right(id, 1), 1000000, 'PAID', 'state-' || right(id, 1), now(), now() + interval '1 day'
FROM unnest(ARRAY['00000000-0000-7000-8000-000000000001', '00000000-0000-7000-8000-000000000002']) id;

INSERT INTO attempts (id, payment_id, number, method, provider, reference_id, provider_key, status, not_created_reason, provider_transaction_id, created_at, expires_at, paid_idr)
SELECT id, id, 1, 'QRIS', 'XENDIT', checkout_token, checkout_token, 'PAID', '', checkout_token, now(), now() + interval '1 day', 1000000
FROM payments WHERE merchant_id = 'fuzz' AND order_reference LIKE 'state-%';

INSERT INTO refunds (id, attempt_id, amount_idr, status, reference_id, provider_key, provider_refund_id, provider_code, created_at, next_lookup_at)
SELECT gen_random_uuid(), '00000000-0000-7000-8000-000000000001', 1, 'NEEDS_REVIEW', 'state-' || n, 'state-' || n, '', '', now() - interval '1 day', now() + interval '1 day'
FROM generate_series(1, 40) n;

INSERT INTO review_items (id, attempt_id, provider, provider_transaction_id, amount_idr, reason, created_at, paid_at)
SELECT gen_random_uuid(), '00000000-0000-7000-8000-000000000002', 'XENDIT', 'extra-' || n, 1000, CASE n % 2 WHEN 0 THEN 'EXTRA_PAYMENT' ELSE 'WRONG_AMOUNT' END, now(), now()
FROM generate_series(1, 40) n;
