{ pkgs, self }:
let
  package = self.packages.${pkgs.stdenv.hostPlatform.system}.raidho;
  password = "vm-test-password";
  adminToken = "raidho_admin_vmtest";
  passwordHashFile = pkgs.runCommand "raidho-vm.pwhash" { nativeBuildInputs = [ package ]; } ''
    printf %s ${password} | raidho hash-password > $out
  '';
  envFile = pkgs.runCommand "raidho-vm.env" { } ''
    printf 'RAIDHO_ADMIN_TOKEN_HASH=%s\n' "$(printf %s ${adminToken} | sha256sum | cut -d' ' -f1)" > $out
  '';
in
pkgs.testers.nixosTest {
  name = "raidho";

  nodes.machine = {
    imports = [ self.nixosModules.default ];
    services.raidho = {
      enable = true;
      hostname = "raidho.test";
      environmentFile = "${envFile}";
      adminPasswordHashFile = "${passwordHashFile}";
    };
    systemd.services.raidho = {
      after = [ "mock-upstream.service" ];
      environment = {
        RAIDHO_MODELS_DEV_URL = "http://127.0.0.1:9000/api.json";
        RAIDHO_GROK_API_URL = "http://127.0.0.1:9001";
        RAIDHO_GROK_AUTH_URL = "http://127.0.0.1:9001";
      };
    };
    systemd.services.mock-upstream = {
      wantedBy = [ "multi-user.target" ];
      serviceConfig.ExecStart = "${pkgs.python3}/bin/python3 ${./mock-upstream.py}";
    };
    environment.systemPackages = [
      pkgs.curl
      pkgs.jq
    ];
  };

  testScript = ''
    from datetime import timedelta

    admin = "RAIDHO_ADMIN_TOKEN=${adminToken}"
    api = "http://127.0.0.1:8484"

    machine.wait_for_unit("mock-upstream.service")
    machine.wait_for_unit("raidho.service")
    machine.wait_for_open_port(8484)
    machine.wait_for_open_port(9000)
    machine.wait_for_open_port(9001)

    with subtest("service user, healthz, metrics, CSP and asset hardening"):
        machine.succeed("test $(stat -c %U:%G /var/lib/raidho) = raidho:raidho")
        machine.succeed(f"curl -sf {api}/healthz | jq -e '.ok == true'")
        metrics = machine.succeed(f"curl -sf {api}/metrics")
        assert 'raidho_drift_total{signal="price_fetch_failed"}' in metrics, metrics
        headers = machine.succeed(f"curl -sfI {api}/")
        assert "content-security-policy:" in headers.lower(), headers
        assert "frame-ancestors 'none'" in headers.lower(), headers
        assert "base-uri 'none'" in headers.lower(), headers
        assert "x-content-type-options: nosniff" in headers.lower(), headers
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} {api}/assets/index.html) = 404")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} {api}/assets/admin.html) = 404")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} {api}/assets/) = 404")
        css_headers = machine.succeed(f"curl -sfI {api}/assets/app.css")
        assert "x-content-type-options: nosniff" in css_headers.lower(), css_headers
        assert "etag:" in css_headers.lower(), css_headers

    with subtest("admin needs credentials"):
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -X POST {api}/api/admin/models/refresh) = 401")
        machine.fail("raidho keys create nope")

    with subtest("a static upstream and a key"):
        machine.succeed(f"{admin} raidho upstreams add mock --base-url http://127.0.0.1:9000 --auth none --formats chat,responses,messages --price-provider mockai")
        key = machine.succeed(f"{admin} raidho keys create vm --json | jq -r .secret").strip()
        assert key.startswith("raidho_"), key
        models = machine.succeed("raidho models")
        assert "mock/tiny" in models, models

    def call(path, body, auth=f"Authorization: Bearer {key}"):
        return machine.succeed(f"curl -sf -H '{auth}' -H 'content-type: application/json' -d '{body}' {api}{path}")

    with subtest("every format passes through"):
        assert "hello" in call("/v1/chat/completions", '{"model":"mock/tiny","messages":[{"role":"user","content":"hi"}]}')
        assert "hello" in call("/v1/chat/completions", '{"model":"mock/tiny","stream":true,"messages":[{"role":"user","content":"hi"}]}')
        assert "response.completed" in call("/v1/responses", '{"model":"mock/tiny","stream":true,"input":"hi"}')
        assert "message_stop" in call("/v1/messages", '{"model":"mock/tiny","stream":true,"max_tokens":8,"messages":[{"role":"user","content":"hi"}]}', auth=f"x-api-key: {key}")

    with subtest("a grok account against a mock xAI"):
        out = machine.succeed(f"{admin} raidho accounts add grok --alias sg")
        assert "enrolled grok sg" in out, out
        models = machine.succeed("raidho models")
        assert "grok-4.6" in models, models
        assert "grok-imagine" not in models, models
        assert "response.completed" in call("/v1/responses", '{"model":"grok-4.6","stream":true,"input":"hi"}')
        machine.wait_until_succeeds("raidho requests --json | jq -e '[.attempts[] | select(.upstream == \"grok\" and .account == \"sg\" and .status == 200 and .cost_micros > 0)] | length == 1'", timeout=timedelta(seconds=30))
        machine.succeed("raidho accounts --json | jq -e '.accounts[] | select(.alias == \"sg\") | .quota.windows[] | select(.name == \"7d\" and .shared and .used == 0.25)'")

    with subtest("refusals"):
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -H 'Authorization: Bearer raidho_wrong' -d '{{}}' {api}/v1/chat/completions) = 401")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -H 'Authorization: Bearer {key}' -d '{{\"model\":\"mock/nope\",\"messages\":[]}}' {api}/v1/chat/completions) = 404")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -H 'Host: evil.example' {api}/api/overview) = 421")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -X POST -H 'Authorization: Bearer ${adminToken}' -H 'Origin: https://evil.example' -H 'Sec-Fetch-Site: cross-site' {api}/api/admin/models/refresh) = 403")

    with subtest("the ledger records tokens and cost"):
        machine.succeed("raidho usage --by key --json | jq -e '[.. | objects | select(.label? == \"vm\")][0] | .requests >= 5 and .input > 0 and .cache_read > 0 and .output > 0 and .cost_micros > 0'")
        machine.succeed(f"curl -sf {api}/api/overview | jq -e .today.requests")
        machine.succeed("raidho requests --json | jq -e 'tostring | test(\"mock/tiny\")'")

    with subtest("password login sets a session cookie"):
        machine.succeed(f"curl -sf -c /tmp/jar -H 'content-type: application/json' -d '{{\"password\":\"${password}\"}}' {api}/api/admin/login")
        machine.succeed(f"curl -sf -b /tmp/jar {api}/api/admin/session")
        machine.succeed(f"test $(curl -s -o /dev/null -w %{{http_code}} -H 'content-type: application/json' -d '{{\"password\":\"wrong\"}}' {api}/api/admin/login) -ge 400")

    with subtest("state survives a restart"):
        machine.succeed("systemctl restart raidho.service")
        machine.wait_for_open_port(8484)
        machine.succeed(f"curl -sf {api}/healthz | jq -e '.ok == true'")
        models = machine.succeed("raidho models")
        assert "mock/tiny" in models, models
        assert "hello" in call("/v1/chat/completions", '{"model":"mock/tiny","messages":[{"role":"user","content":"hi"}]}')
        machine.succeed("raidho accounts --json | jq -e '.accounts[] | select(.alias == \"sg\" and .kind == \"grok\")'")
        assert "grok-4.6" in models, models
        assert "response.completed" in call("/v1/responses", '{"model":"grok-4.6","stream":true,"input":"hi"}')
        metrics_after = machine.succeed(f"curl -sf {api}/metrics")
        assert 'raidho_attempts_total{upstream="grok",outcome="completed"}' in metrics_after, metrics_after
  '';
}
