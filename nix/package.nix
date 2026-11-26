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

  vendorHash = "sha256-vQmpa3dx7l5hXeA/odzNMtPgPg++2YVqkxghFh9IODk=";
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
