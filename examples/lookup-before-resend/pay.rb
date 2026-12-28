# Pays an invoice's contractor. The attempt is written down first; an unclear one is looked up before anything is sent again.
require "net/http"; require "json"; require "uri"
STORE = "sent.json"
def stripe(cls, path, form = nil, key = nil)
  uri = URI("https://api.stripe.com" + path)
  req = cls.new(uri); req["Authorization"] = "Bearer #{ENV["STRIPE_SECRET_KEY"]}"; req["Idempotency-Key"] = key if key
  req.set_form_data(form) if form
  r = Net::HTTP.start(uri.host, uri.port, use_ssl: true, max_retries: 0) { |h| h.request(req) }
  raise "stripe #{r.code}" unless r.code == "200"
  JSON.parse(r.body)
end
invoice = ARGV[0]
rows = File.exist?(STORE) ? JSON.parse(File.read(STORE)) : {}
write = ->(row) { rows[invoice] = row; File.write(STORE + ".new", JSON.dump(rows)); File.rename(STORE + ".new", STORE) }
row = rows[invoice]
if row && row["state"] == "paid" then puts "paid #{row["transfer"]}"; exit end
if row
  hit = stripe(Net::HTTP::Get, "/v1/transfers?transfer_group=inv_#{invoice}")["data"].first
  if hit then write.({ "state" => "paid", "transfer" => hit["id"] }); puts "paid #{hit["id"]}"; exit end
end
write.({ "state" => "sending" })
t = stripe(Net::HTTP::Post, "/v1/transfers", { amount: 12500, currency: "usd", destination: "acct_1Contractor", transfer_group: "inv_#{invoice}" }, "inv_#{invoice}")
write.({ "state" => "paid", "transfer" => t["id"] }); puts "paid #{t["id"]}"
