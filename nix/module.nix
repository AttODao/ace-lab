{
  config,
  lib,
  pkgs,
  utils,
  ...
}:
let
  cfg = config.services.ace-lab;
  dataDirStr = toString cfg.dataDir;
  configDirStr = "${cfg.configDir}";
  baseModelsDirStrs = map (p: "${p}") cfg.baseModelsDirs;
  pluginDirStrs = map (p: "${p}") cfg.plugins;
  checkConfigArgs = [
    "check-config"
    "--config-dir"
    configDirStr
  ]
  ++ lib.concatMap (dir: [
    "--base-models-dir"
    dir
  ]) baseModelsDirStrs
  ++ lib.concatMap (dir: [
    "--plugin-dir"
    dir
  ]) pluginDirStrs;
  daemonArgs = [
    "daemon"
    "--config-dir"
    configDirStr
    "--data-dir"
    dataDirStr
    "--runtime-dir"
    "/run/${cfg.runtimeDir}"
  ]
  ++ lib.concatMap (dir: [
    "--base-models-dir"
    dir
  ]) baseModelsDirStrs
  ++ lib.concatMap (dir: [
    "--plugin-dir"
    dir
  ]) pluginDirStrs
  ++ lib.optionals (cfg.listenAddr != null) [
    "--listen"
    cfg.listenAddr
  ]
  ++ lib.optionals (cfg.compatListenAddr != null) [
    "--compat-listen"
    cfg.compatListenAddr
  ]
  ++ lib.optionals (cfg.authTokenFile != null) [
    "--auth-token-file"
    (toString cfg.authTokenFile)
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
      type = lib.types.path;
      default = "/etc/ace-lab";
      description = "Directory containing config.toml, engines.toml, routing.toml, and models/*.toml.";
    };

    dataDir = lib.mkOption {
      type = lib.types.path;
      default = "/var/lib/ace-lab";
      description = "Writable state directory containing db/, blobs/, worktrees/, and scratch/.";
    };

    runtimeDir = lib.mkOption {
      type = lib.types.strMatching "[a-zA-Z0-9._-]+(/[a-zA-Z0-9._-]+)*";
      default = "ace-lab";
      description = "Subdirectory name under /run created with mode 0700 for leader.lock, ipc.sock, and steer queues.";
    };

    baseModelsDirs = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [ ];
      description = "Additional base models directories passed via repeatable --base-models-dir.";
    };

    plugins = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [ ];
      description = "External drop-in plugin directories passed to ace-lab via --plugin-dir.";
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

    authTokenFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional path to a file containing the API authentication token passed via --auth-token-file.";
    };

    memoryHigh = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = "3584M";
      description = "systemd MemoryHigh cgroup limit for ace-labd (daemon + warm ACP workers).";
    };

    memoryMax = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = "4096M";
      description = "systemd MemoryMax cgroup limit for ace-labd (daemon + warm ACP workers).";
    };

    extraPackages = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      description = "Extra runtime packages added to ace-labd PATH (e.g. ACP engines, offload CLI).";
    };

    extraReadWritePaths = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [ ];
      description = "Additional writable paths granted to ace-labd under ProtectSystem=strict.";
    };

    environmentFiles = lib.mkOption {
      type = lib.types.listOf lib.types.path;
      default = [ ];
      description = "EnvironmentFile paths loaded by ace-labd for secrets/runtime env.";
    };

    extraArgs = lib.mkOption {
      type = lib.types.listOf lib.types.str;
      default = [ ];
      description = "Extra command-line arguments appended to ace-lab daemon.";
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = !(lib.any (seg: seg == "." || seg == "..") (lib.splitString "/" cfg.runtimeDir));
        message = "services.ace-lab.runtimeDir must not contain '.' or '..' path segments.";
      }
    ];

    users.users.${cfg.user} = lib.mkIf (cfg.user == "ace-lab") {
      isSystemUser = true;
      group = cfg.group;
      home = dataDirStr;
    };

    users.groups.${cfg.group} = lib.mkIf (cfg.group == "ace-lab") { };

    environment.systemPackages = [ cfg.package ];

    systemd.tmpfiles.rules = lib.mkIf (dataDirStr != "/var/lib/ace-lab") [
      "d ${dataDirStr} 0700 ${cfg.user} ${cfg.group} -"
    ];

    systemd.services.ace-labd = {
      description = "ace-lab headless multi-project ACP orchestrator";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      wantedBy = [ "multi-user.target" ];

      path = [
        cfg.package
        pkgs.git
        pkgs.openssh
      ]
      ++ cfg.extraPackages;

      environment = {
        HOME = dataDirStr;
        XDG_DATA_HOME = "${dataDirStr}/.local/share";
        XDG_CONFIG_HOME = "${dataDirStr}/.config";
        XDG_RUNTIME_DIR = "/run/${cfg.runtimeDir}";
      };

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        ExecStartPre = utils.escapeSystemdExecArgs ([ (lib.getExe cfg.package) ] ++ checkConfigArgs);
        ExecStart = utils.escapeSystemdExecArgs ([ (lib.getExe cfg.package) ] ++ daemonArgs);
        EnvironmentFile = lib.mkIf (cfg.environmentFiles != [ ]) (map toString cfg.environmentFiles);
        StateDirectory = lib.mkIf (dataDirStr == "/var/lib/ace-lab") "ace-lab";
        StateDirectoryMode = "0700";
        UMask = "0077";
        RuntimeDirectory = cfg.runtimeDir;
        RuntimeDirectoryMode = "0700";
        ReadWritePaths = [
          dataDirStr
          "/run/${cfg.runtimeDir}"
        ]
        ++ map toString cfg.extraReadWritePaths;
        KillMode = "mixed";
        TimeoutStopSec = "40s";
        MemoryHigh = lib.mkIf (cfg.memoryHigh != null) cfg.memoryHigh;
        MemoryMax = lib.mkIf (cfg.memoryMax != null) cfg.memoryMax;
        Restart = "on-failure";
        RestartSec = "5s";
        NoNewPrivileges = true;
        PrivateTmp = true;
        ProtectSystem = "strict";
        ProtectHome = "read-only";
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        RestrictSUIDSGID = true;
        LockPersonality = true;
        CapabilityBoundingSet = "";
      };
    };
  };
}
