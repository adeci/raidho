self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.raidho;
  credentials =
    lib.optional (cfg.adminPasswordHashFile != null) "admin_password_hash:${cfg.adminPasswordHashFile}"
    ++ lib.optional (cfg.adminTokenHashFile != null) "admin_token_hash:${cfg.adminTokenHashFile}"
    ++ lib.optional (cfg.scrubHmacKeyFile != null) "scrub_hmac_key:${cfg.scrubHmacKeyFile}";
in
{
  options.services.raidho = {
    enable = lib.mkEnableOption "raidho";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.raidho;
      defaultText = lib.literalExpression "raidho.packages.\${system}.raidho";
      description = "The raidho package to run.";
    };

    listen = lib.mkOption {
      type = lib.types.str;
      default = "127.0.0.1:8484";
      description = "Address the router listens on; put a TLS proxy in front of it.";
    };

    hostname = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "raidho.example.com";
      description = "If set, requests for any other host except localhost, 127.0.0.1 and ::1 get 421. Not needed behind a reverse proxy that routes by name.";
    };

    timezone = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = config.time.timeZone;
      defaultText = lib.literalExpression "config.time.timeZone";
      example = "America/New_York";
      description = "IANA timezone for raidho daily/monthly boundaries and dashboard timestamps.";
    };

    retentionDays = lib.mkOption {
      type = lib.types.ints.positive;
      default = 730;
      description = "Days of ledger rows to keep.";
    };

    captureRetentionDays = lib.mkOption {
      type = lib.types.ints.unsigned;
      default = 90;
      description = "Days of captured payloads to keep; 0 disables age expiry.";
    };

    captureMaxGB = lib.mkOption {
      type = lib.types.numbers.nonnegative;
      default = 0;
      description = "Maximum live size of captures.db in GiB; 0 is unlimited.";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/raidho.env";
      description = ''
        Runtime path to a systemd EnvironmentFile with RAIDHO_ADMIN_PASSWORD_HASH
        (argon2id, from `raidho hash-password`) and/or RAIDHO_ADMIN_TOKEN_HASH
        (hex SHA-256 of the CLI admin token). Typed as str so secret paths are
        never copied into the Nix store.
      '';
    };

    adminPasswordHashFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/raidho-admin-password-hash";
      description = ''
        Runtime path to a file containing the argon2id PHC string of the admin
        password (from `raidho hash-password`), loaded via systemd LoadCredential
        as `admin_password_hash`.
      '';
    };

    adminTokenHashFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/raidho-admin-token-hash";
      description = ''
        Runtime path to a file containing the hex SHA-256 of the CLI admin token,
        loaded via systemd LoadCredential as `admin_token_hash`.
      '';
    };

    scrubConfig = lib.mkOption {
      type = lib.types.nullOr (lib.types.either lib.types.path lib.types.str);
      default = null;
      description = ''
        Optional JSON config file for outbound secret scrubbing. A Nix path is
        copied into the world-readable /nix/store; pass a runtime string path
        (e.g. "/run/secrets/raidho-scrub.json") if custom rules or allowlists
        are sensitive.
      '';
    };

    scrubHmacKeyFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      example = "/run/secrets/raidho-scrub-hmac-key";
      description = ''
        Runtime path to a file containing the 32-byte (or 64-hex-char) scrub HMAC
        key, loaded via systemd LoadCredential as `scrub_hmac_key`. Typed as str
        so secret paths are never copied into the Nix store. If unset, raidho
        generates `/var/lib/raidho/scrub.key` on first start.
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [ cfg.package ];

    users.users.raidho = {
      isSystemUser = true;
      group = "raidho";
      home = "/var/lib/raidho";
    };
    users.groups.raidho = { };

    systemd.services.raidho = {
      description = "raidho";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      environment = {
        RAIDHO_LISTEN = cfg.listen;
        RAIDHO_HOSTNAME = lib.mkIf (cfg.hostname != null) cfg.hostname;
        RAIDHO_STATE_DIR = "/var/lib/raidho";
        RAIDHO_RETENTION_DAYS = toString cfg.retentionDays;
        RAIDHO_CAPTURE_RETENTION_DAYS = toString cfg.captureRetentionDays;
        RAIDHO_CAPTURE_MAX_GB = toString cfg.captureMaxGB;
        RAIDHO_SCRUB_CONFIG = lib.mkIf (cfg.scrubConfig != null) "${cfg.scrubConfig}";
        ZONEINFO = "${pkgs.tzdata}/share/zoneinfo";
        RAIDHO_TZ = lib.mkIf (cfg.timezone != null) cfg.timezone;
        TZ = lib.mkIf (cfg.timezone != null) cfg.timezone;
      };
      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} serve";
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        LoadCredential = lib.mkIf (credentials != [ ]) credentials;
        Restart = "on-failure";
        RestartSec = 2;
        User = "raidho";
        Group = "raidho";
        StateDirectory = "raidho";
        StateDirectoryMode = "0700";
        UMask = "0077";
        CapabilityBoundingSet = "";
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        NoNewPrivileges = true;
        PrivateDevices = true;
        PrivateTmp = true;
        ProcSubset = "pid";
        ProtectClock = true;
        ProtectControlGroups = true;
        ProtectHome = true;
        ProtectHostname = true;
        ProtectKernelLogs = true;
        ProtectKernelModules = true;
        ProtectKernelTunables = true;
        ProtectProc = "invisible";
        ProtectSystem = "strict";
        RestrictAddressFamilies = [
          "AF_INET"
          "AF_INET6"
          "AF_UNIX"
        ];
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        SystemCallArchitectures = "native";
        SystemCallFilter = [
          "@system-service"
          "~@privileged"
        ];
      };
    };
  };
}
