"""Changes valid values in ways that no schema can ask for. An invalid value stays
as it is, because the API must refuse it."""

import re
import uuid

import schemathesis


def fresh(value, limit):
    """Makes a value unique, and keeps its start and a length at the limit."""
    return value[: limit - 16] + uuid.uuid4().hex[:16]


@schemathesis.hook
def before_call(ctx, case, kwargs):
    # A key or an order reference that was used before gets a 409 or a 422, and
    # that would hide a valid request that the API refuses.
    key = (case.headers or {}).get("Idempotency-Key")
    if isinstance(key, str) and re.fullmatch("[ -~]{1,255}", key):
        case.headers["Idempotency-Key"] = fresh(key, 255)
    if not isinstance(case.body, dict):
        return
    # Xendit stays on, because without it no other operation can make a payment.
    # Two entries for one provider are wrong, but no schema can say so.
    routes = case.body.get("providers")
    if "/methods/" in case.path and isinstance(routes, list) and len(routes) == 3:
        names = ["xendit", "midtrans", "doku"]
        valid = all(
            isinstance(r, dict)
            and set(r) == {"provider", "payments", "refunds"}
            and r["provider"] in names
            and isinstance(r["payments"], bool)
            and isinstance(r["refunds"], bool)
            for r in routes
        )
        if valid:
            start = names.index(routes[0]["provider"])
            for i, r in enumerate(routes):
                r["provider"] = names[(start + i) % 3]
                if r["provider"] == "xendit":
                    r["payments"] = True
                    r["refunds"] = case.path_parameters.get("method") in ("qris", "dana", "shopeepay")
    order = case.body.get("order_reference")
    if isinstance(order, str) and re.fullmatch(r"[^\x00-\x1f\x7f-\x9f]{1,100}", order):
        case.body["order_reference"] = fresh(order, 100)
    # JSON Schema calls 25000.0 an integer, but the API wants 25000.
    amount = case.body.get("amount_idr")
    if isinstance(amount, float) and amount.is_integer():
        case.body["amount_idr"] = int(amount)
