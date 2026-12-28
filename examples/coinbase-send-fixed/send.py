"""Pays an invoice in USDC from a Coinbase account: python3 send.py <invoice>"""
import json, os, sqlite3, sys, urllib.request, uuid

invoice = sys.argv[1]
db = sqlite3.connect("invoices.db")
db.execute("create table if not exists sent (invoice text primary key, tx text)")
row = db.execute("select tx from sent where invoice = ?", (invoice,)).fetchone()
if row:
    print(f"invoice {invoice} already sent: {row[0]}")
    sys.exit(0)

request = urllib.request.Request(
    f"https://api.coinbase.com/v2/accounts/{os.environ['COINBASE_ACCOUNT']}/transactions",
    method="POST",
    headers={"Authorization": f"Bearer {os.environ['COINBASE_TOKEN']}", "Content-Type": "application/json"},
    data=json.dumps({
        "type": "send",
        "to": "0x70997970C51812dc3A010C7d01b50e0d17dc79C8",
        "amount": "25.00",
        "currency": "USDC",
        "description": f"invoice {invoice}",
        "idem": str(uuid.uuid5(uuid.NAMESPACE_URL, f"invoice/{invoice}")),  # the same for every attempt
    }).encode(),
)
with urllib.request.urlopen(request, timeout=20) as answer:
    tx = json.load(answer)["data"]["id"]

db.execute("insert into sent values (?, ?)", (invoice, tx))
db.commit()
print(f"invoice {invoice} sent: {tx}")
