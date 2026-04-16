"""Makes payments through the API, so that refunds have money to return. It stops if
the network reaches the internet, because no request may get to a real provider."""

import json
import os
import socket
import time
import urllib.request

api = "http://gateway-service:8080"
headers = {"Authorization": "Bearer " + os.environ["API_KEY"], "Content-Type": "application/json"}

try:
    socket.create_connection(("1.1.1.1", 443), timeout=3).close()
except OSError:
    pass
else:
    raise SystemExit("this network reaches the internet")

for _ in range(60):
    try:
        urllib.request.urlopen(api + "/healthz", timeout=2)
        break
    except OSError:
        time.sleep(1)

for i in range(60):
    method = ["qris", "dana", "qris", "shopeepay", "va", "ovo"][i % 6]
    body = {"order_reference": f"seed-{i}", "amount_idr": 1_000_000, "method": method}
    if method == "ovo":
        body["customer_phone"] = "081234567890"
    request = urllib.request.Request(
        api + "/v1/payments", json.dumps(body).encode(), {**headers, "Idempotency-Key": f"seed-{i}"}
    )
    with urllib.request.urlopen(request, timeout=40) as answer:
        status = json.load(answer)["status"]
        assert status == "paid", f"seed-{i} is {status}"
