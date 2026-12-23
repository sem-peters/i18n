#!/usr/bin/env perl
use strict;
use warnings;
use FindBin ();
use lib "$FindBin::Bin/lib";
use Cwd qw(abs_path);
use JSON::PP ();
use Test::More;
use I18N::Contract::Util qw(read_bytes slurp_json);

my $ROOT = abs_path("$FindBin::Bin/../../..");
my $OPENAPI = "$ROOT/api/openapi/v1/openapi.json";
my $FIXTURE = "$ROOT/docs/contract/fixtures/deletion/confirmation-hold-v1.json";
my $api = slurp_json($OPENAPI);
my $hold = slurp_json($FIXTURE);
my $adr = read_bytes("$ROOT/docs/adr/0010-openapi-paths-and-error-codes.md");

sub operation_at {
  my ($path, $method) = @_;
  return $api->{paths}{$path}{$method};
}

sub resolved_parameters {
  my ($operation, $item) = @_;
  my @parameters = (@{$item->{parameters} || []}, @{$operation->{parameters} || []});
  return map {
    my $parameter = $_;
    if (exists $parameter->{'$ref'}) {
      my $ref = $parameter->{'$ref'};
      die "unexpected external parameter $ref" unless $ref =~ m{^#/components/parameters/(.+)$};
      my $name = $1;
      $api->{components}{parameters}{$name};
    } else {
      $parameter;
    }
  } @parameters;
}

ok(!exists($api->{components}{parameters}{Confirm}), 'obsolete boolean Confirm component is absent');
my $openapi_bytes = read_bytes($OPENAPI);
unlike($openapi_bytes, qr{#/components/parameters/Confirm}, 'no OpenAPI reference presents Confirm as approved');

my %seen;
for my $path (keys %{$api->{paths}}) {
  for my $method (qw(get post put patch delete)) {
    my $operation = $api->{paths}{$path}{$method} or next;
    my $id = $operation->{operationId} or next;
    ok(!$seen{$id}++, "operationId $id remains unique");
  }
}
ok(!exists($seen{prepareDeletion}) && !exists($seen{applyDeletion}), 'generic replacement deletion operationIds remain absent');

for my $expected (@{$hold->{operations}}) {
  my $id = $expected->{operationId};
  my $item = $api->{paths}{$expected->{path}};
  ok($item, "$id route is preserved at $expected->{path}");
  my $operation = operation_at($expected->{path}, $expected->{method});
  ok($operation, "$id method is preserved");
  next unless $operation;
  is($operation->{operationId}, $id, "$id operationId is unchanged");
  is($operation->{'x-adr-status'}, $expected->{xAdrStatus}, "$id existing preservation status is unchanged");
  is($operation->{'x-confirmation-contract'}{status}, 'held', "$id public confirmation is explicitly held");
  is($operation->{'x-confirmation-contract'}{deferredUntil}, 'P7-006', "$id future public confirmation owner/phase is P7-006");
  is($operation->{'x-confirmation-contract'}{owner}, 'P7-006', "$id names P7-006 as future public owner");
  is($operation->{'x-confirmation-contract'}{internalPrimitiveOwner}, 'P1-010', "$id keeps P1-010 internal-only");
  ok(!$operation->{'x-confirmation-contract'}{booleanConfirmApproved} && !$operation->{'x-confirmation-contract'}{publicAlgorithmApproved}, "$id does not present boolean or another public algorithm as approved");
  my @parameters = resolved_parameters($operation, $item);
  ok(!grep({ ($_->{name} // '') eq 'confirm' } @parameters), "$id has no boolean confirm query parameter");
  my ($idempotency) = grep { ($_->{name} // '') eq 'Idempotency-Key' && $_->{required} } @parameters;
  ok($idempotency, "$id retains required API-008 Idempotency-Key coverage");
  ok(exists($operation->{responses}{409}) && exists($operation->{responses}{410}), "$id retains mismatch/expiry response coverage");
  my $bytes = JSON::PP->new->canonical->encode($operation);
  unlike($bytes, qr/prepareDeletion|applyDeletion|invalid_confirmation|confirmation_expired|confirmation_stale|confirmation_mismatch|resource_incarnation_conflict|c1_/, "$id introduces no generic/held confirmation artifact");
}

like($adr, qr/Boolean `confirm=true` is removed and is not endorsed, accepted, or presented as approved/, 'ADR-0010 rejects the boolean algorithm explicitly');
like($adr, qr/P7-006 owns any future public confirmation contract/, 'ADR-0010 assigns future public confirmation to P7-006');
like($adr, qr/P1-010 owns only internal impact\/confirmation primitives/, 'ADR-0010 keeps P1-010 internal-only');
like($adr, qr/Confirmation-hold reconciliation/, 'ADR-0010 records the reconciliation');

my $purge = $hold->{unrelatedPreservedConfirmation};
my $purge_operation;
for my $path (keys %{$api->{paths}}) {
  for my $method (qw(get post put patch delete)) {
    my $operation = $api->{paths}{$path}{$method} or next;
    $purge_operation = $operation if ($operation->{operationId} // '') eq $purge->{operationId};
  }
}
ok($purge_operation, 'unrelated cache-purge operation remains present');
is($api->{components}{schemas}{$purge->{schema}}{properties}{$purge->{property}}{const}, $purge->{const}, 'unrelated cache-purge PURGE confirmation coverage is not deleted');

my $idempotency_cases = read_bytes("$ROOT/docs/contract/fixtures/idempotency/decision-cases-v1.json");
like($idempotency_cases, qr/deleteTranslation/, 'existing deleteTranslation API-008 fixture coverage remains present');

diag('DELETION CONTRACT REGRESSION ONLY: routes and API-008 coverage are preserved; no public confirmation algorithm or handler activation is approved.');
done_testing();
