{ lib, buildGoModule }:
buildGoModule {
  pname = "raidho";
  version = "0.1.0";

  src = lib.fileset.toSource {
    root = ../.;
    fileset = lib.fileset.unions [
      ../go.mod
      ../go.sum
      ../cmd
      ../internal
    ];
  };

  vendorHash = "sha256-OYPMQdI8hsGGZ37b3/45alUsW/hAlkTw0rVBSsqETEQ=";
  subPackages = [ "cmd/raidho" ];
  env.CGO_ENABLED = 0;
  ldflags = [
    "-s"
    "-w"
  ];

  meta = {
    description = "A private LLM router with a usage ledger";
    license = lib.licenses.mit;
    mainProgram = "raidho";
  };
}
