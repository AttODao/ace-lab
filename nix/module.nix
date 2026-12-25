{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.ace-lab;
  daemonArgs = [
    "daemon"
    "--config-dir"
    cfg.configDir
  ]
  ++ lib.concatMap (dir: [
    "--base-models-dir"
    dir
  ]) cfg.baseModelsDirs
  ++ lib.optionals (cfg.listenAddr != null) [
    "--listen"
    cfg.listenAddr
  ]
  ++ lib.optionals (cfg.compatListenAddr != null) [
    "--compat-listen"
    cfg.compatListenAddr
  ]
  ++ cfg.extraArgs;
in
{
  options.services.ace-lab = {
    enable = lib.mkEnableOption "ace-lab multi-project ACP orchestrator daemon";

    package = lib.mkOption {
      type = lib.types.package;
      default = pkgs.callPackage ../package.nix { };
      description = "The ace-lab package to run.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "ace-lab";
      description = "System user running ace-labd.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "ace-lab";
      description = "System group running ace-labd.";
    };

    configDir = lib.mkOption {
      type = lib.types.str;
      default = "/etc/ace-lab";
      description = "Directory containing config.toml, engines.toml, routing.toml, and models/*.toml.";
    };

    dataDir = lib.mkOption {
      type = lib.types.str;
      default = "/var/lib/ace-lab";
      description = "Writable state directory containing db/, blobs/, worktrees/, and scratch/.";
    };

    runtimeDir = lib.mkOption {
      type = lib.types.str;
      default = "ace-lab";
      description = "Subdirectory name under /run created with mode 0700 for leader.lock, ipc.sock, and steer queues.";
    };

    baseModelsDirs = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Additional base models directories passed via repeatable --base-models-dir.";
    };

    listenAddr = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Optional override for listen_addr passed via --listen.";
    };

    compatListenAddr = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Optional override for compat_status_listen passed via --compat-listen.";
    };

    memoryHigh = lib.mkOption {
      type = lib.types.str;
      default = "256M";
      description = "systemd MemoryHigh cgroup limit for ace-labd.";
    };

    memoryMax = lib.mkOption {
      type = lib.types.str;
      default = "512M";
      description = "systemd MemoryMax cgroup limit for ace-labd.";
    };

    extraArgs = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Extra command-line arguments appended to ace-lab daemon.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users.${cfg.user} = lib.mkIf (cfg.user == "ace-lab") {
      isSystemUser = true;
      group = cfg.group;
      home = cfg.dataDir;
    };

    users.groups.${cfg.group} = lib.mkIf (cfg.group == "ace-lab") { };

    environment.systemPackages = [ cfg.package ];

    systemd.services.ace-labd = {
      description = "ace-lab headless multi-project ACP orchestrator";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      wantedBy = [ "multi-user.target" ];

      environment = {
        HOME = cfg.dataDir;
        XDG_DATA_HOME = cfg.dataDir;
        XDG_RUNTIME_DIR = "/run/${cfg.runtimeDir}";
      };

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        ExecStart = "${lib.getExe cfg.package} ${lib.escapeShellArgs daemonArgs}";
        StateDirectory = lib.mkIf (cfg.dataDir == "/var/lib/ace-lab") "ace-lab";
        RuntimeDirectory = cfg.runtimeDir;
        RuntimeDirectoryMode = "0700";
        ReadWritePaths = [
          cfg.dataDir
          "/run/${cfg.runtimeDir}"
        ];
        KillMode = "mixed";
        TimeoutStopSec = "40s";
        MemoryHigh = cfg.memoryHigh;
        MemoryMax = cfg.memoryMax;
        Restart = "on-failure";
        RestartSec = "5s";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = "read-only";
      };
    };
  };
}
