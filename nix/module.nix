self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.raidho;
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
      description = "If set, requests for any other host except localhost and 127.0.0.1 get 421. Not needed behind a reverse proxy that routes by name.";
    };

    retentionDays = lib.mkOption {
      type = lib.types.ints.positive;
      default = 730;
      description = "Days of ledger rows to keep.";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = ''
        File with RAIDHO_ADMIN_PASSWORD_HASH (argon2id, from `raidho hash-password`)
        and RAIDHO_ADMIN_TOKEN_HASH (hex SHA-256 of the CLI admin token).
      '';
    };
  };

  config = lib.mkIf cfg.enable {
    environment.systemPackages = [ cfg.package ];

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
      };
      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} serve";
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        Restart = "on-failure";
        RestartSec = 2;
        DynamicUser = true;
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
