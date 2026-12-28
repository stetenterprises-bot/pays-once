"""Pays the seller when a checkout is completed."""
import json, os, sqlite3, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

db = sqlite3.connect("shop.sqlite", check_same_thread=False, isolation_level=None)
db.execute("create table if not exists payouts (checkout text primary key, transfer text)")

def pay(checkout, seller, amount):
    body = urllib.parse.urlencode({"amount": amount, "currency": "usd", "destination": seller, "transfer_group": checkout}).encode()
    req = urllib.request.Request("https://api.stripe.com/v1/transfers", data=body, headers={"Authorization": "Bearer " + os.environ["STRIPE_SECRET_KEY"], "Idempotency-Key": "seller-" + checkout})
    with urllib.request.urlopen(req, timeout=10) as r:
        return json.load(r)["id"]

class App(BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_POST(self):
        event = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        s = event["data"]["object"]
        status = 200
        if event["type"] == "checkout.session.completed":
            if not db.execute("select 1 from payouts where checkout = ?", (s["id"],)).fetchone():
                try:
                    t = pay(s["id"], s["metadata"]["seller"], s["amount_total"])
                    db.execute("insert into payouts values (?, ?)", (s["id"], t))
                except Exception:
                    status = 500
        self.send_response(status); self.end_headers(); self.wfile.write(b"{}")

ThreadingHTTPServer(("127.0.0.1", 8080), App).serve_forever()
