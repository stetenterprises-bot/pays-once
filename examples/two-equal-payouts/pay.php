<?php // Two tips of the same size to the same driver, each paid once.
$db = new PDO("sqlite:tips.sqlite"); $db->setAttribute(PDO::ATTR_ERRMODE, PDO::ERRMODE_EXCEPTION);
$db->exec("create table if not exists tips (id text primary key, paid text)");
foreach (["tip_a", "tip_b"] as $tip) {
  if ($db->query("select 1 from tips where id = '$tip'")->fetch()) continue;
  $c = curl_init("https://api.stripe.com/v1/transfers");
  curl_setopt_array($c, [CURLOPT_RETURNTRANSFER => true, CURLOPT_USERPWD => getenv("STRIPE_SECRET_KEY") . ":", CURLOPT_HTTPHEADER => ["Idempotency-Key: $tip"],
    CURLOPT_POSTFIELDS => http_build_query(["amount" => 500, "currency" => "usd", "destination" => "acct_1Driver", "transfer_group" => $tip])]);
  $r = json_decode((string) curl_exec($c), true);
  if (curl_getinfo($c, CURLINFO_RESPONSE_CODE) !== 200) { fwrite(STDERR, "tip $tip not paid\n"); exit(1); }
  $db->prepare("insert into tips values (?, ?)")->execute([$tip, $r["id"]]);
}
echo "both tips paid\n";
