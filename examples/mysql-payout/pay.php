<?php // Pays every open payout. Marks the row first, pays, then stores the id.
$db = new PDO("mysql:host=127.0.0.1;dbname=app", "app", "app", [PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION]);
if (($argv[1] ?? "") === "setup") { $db->exec("create table payouts (id int primary key, seller varchar(40), cents int, state varchar(10), ref varchar(60))"); $db->exec("insert into payouts values (1, 'acct_1A', 2500, 'open', null), (2, 'acct_1B', 9900, 'open', null)"); exit; }
foreach ($db->query("select * from payouts where state <> 'paid' order by id")->fetchAll() as $p) {
  $db->exec("update payouts set state = 'sending' where id = $p[id]");
  $c = curl_init("https://api.stripe.com/v1/transfers");
  curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_USERPWD => "sk_test_x:", CURLOPT_HTTPHEADER => ["Idempotency-Key: " . uniqid("payout_")], CURLOPT_POSTFIELDS => http_build_query(["amount" => $p["cents"], "currency" => "usd", "destination" => $p["seller"]])]);
  $r = json_decode((string) curl_exec($c), true);
  if (isset($r["id"])) $db->prepare("update payouts set state = 'paid', ref = ? where id = ?")->execute([$r["id"], $p["id"]]);
}
