"""Sends one payout and retries by itself when the line drops."""
import json, time, urllib.request, urllib.error
def send():
    req = urllib.request.Request("https://api.acmepay.com/v1/transfers", data=json.dumps({"amount": 1500, "currency": "EUR", "destination": {"id": "seller_9"}}).encode(), headers={"Content-Type": "application/json"})
    return json.load(urllib.request.urlopen(req, timeout=10))
for wait in (0, 0.1, 0.3):
    time.sleep(wait)
    try:
        print("sent", send()["id"]); break
    except (urllib.error.URLError, ConnectionError, OSError):
        continue
else:
    raise SystemExit("not sent")
