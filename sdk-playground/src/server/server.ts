// The SSO backend: signs a login for one test user, for anyone who asks. For local tests only.
import { createHmac } from "node:crypto";
import { createServer } from "node:http";

const secret = process.env.METABASE_JWT_SHARED_SECRET;
if (!secret) throw new Error("METABASE_JWT_SHARED_SECRET is not set");

const encode = (value: object) => Buffer.from(JSON.stringify(value)).toString("base64url");

function signJWT(claims: object) {
  const body = `${encode({ alg: "HS256", typ: "JWT" })}.${encode(claims)}`;
  return `${body}.${createHmac("sha256", secret!).update(body).digest("base64url")}`;
}

createServer((req, res) => {
  res.setHeader("Access-Control-Allow-Origin", req.headers.origin ?? "*");
  res.setHeader("Access-Control-Allow-Credentials", "true");
  res.setHeader("Access-Control-Allow-Headers", "*");
  res.setHeader("Vary", "Origin");
  if (req.method === "OPTIONS") return void res.writeHead(204).end();
  if (req.method !== "GET" || req.url?.split("?")[0] !== "/api/sso/metabase") return void res.writeHead(404).end();

  const jwt = signJWT({
    email: "sdk@example.com",
    first_name: "SDK",
    last_name: "Tester",
    exp: Math.floor(Date.now() / 1000) + 600,
  });
  res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ jwt }));
}).listen(Number(process.env.PORT), "127.0.0.1");
