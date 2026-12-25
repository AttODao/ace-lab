{
  lib,
  buildGoModule,
}:
buildGoModule {
  pname = "ace-lab";
  version = "0.1.0";
  src = lib.cleanSource ./.;
  vendorHash = "sha256-nu1wXSTBEEXbBkV68HMIfo2qau5yJVDlqNTaipw2NxQ=";
  subPackages = [ "cmd/ace-lab" ];
  env.CGO_ENABLED = "0";
  ldflags = [
    "-s"
    "-w"
  ];
  doCheck = false;
  postInstall = ''
    ln -s ace-lab $out/bin/ace-ctl
    ln -s ace-lab $out/bin/ace-migrate
  '';
  meta = {
    description = "Pure-Go headless evidence-first multi-project orchestrator for BYO ACP engines";
    license = lib.licenses.gpl3Plus;
    mainProgram = "ace-lab";
  };
}
