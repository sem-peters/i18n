#!/usr/bin/env perl
use strict;
use warnings;
use FindBin ();
use lib "$FindBin::Bin/lib";
use Cwd qw(abs_path);
use JSON::PP ();
use Test::More;
use Digest::SHA qw(sha256);
use MIME::Base64 qw(encode_base64);
use I18N::Contract::Util qw(read_bytes slurp_json deep_merge);
use I18N::Contract::Schema qw(schema_errors);

my $ROOT = abs_path("$FindBin::Bin/../../..");
my $DIR = "$ROOT/docs/contract/fixtures/identity";
my $SCHEMAS = "$ROOT/docs/contract/schemas";
my $OPENAPI = "$ROOT/api/openapi/v1/openapi.json";
my $cases = slurp_json("$DIR/cli-device-token-state-cases-v1.json");
my $api = slurp_json($OPENAPI);

sub check_expected {
  my ($actual, $expected, $label) = @_;
  for my $key (sort keys %$expected) {
    ok(exists($actual->{$key}), "$label: $key is present");
    if (exists($actual->{$key})) {
      is($actual->{$key}, $expected->{$key}, "$label: $key");
    }
  }
}

sub evaluate_device {
  my ($case) = @_;
  my $state = deep_merge($cases->{device}{initial}, $case->{overrides} || {});
  my $now = $cases->{baseTimeMs} + ($case->{nowOffsetMs} || 0);
  my $input_user = $case->{inputUserId} // 'user-01';
  my $decision = $case->{decision} // '';
  my %actual = (
    status => 0, error => '', code => '', decision => $decision,
    tokenIssued => 0, secretReturned => 0,
  );

  if (($case->{event} // '') eq 'poll') {
    if ($case->{invalidClient}) {
      @actual{qw(status error)} = (401, 'invalid_client');
    } elsif ($case->{invalidVerifier}) {
      @actual{qw(status error)} = (400, 'invalid_grant');
    } elsif ($state->{state} eq 'consumed' || $state->{state} eq 'revoked') {
      @actual{qw(status error)} = (400, 'invalid_grant');
    } elsif ($state->{state} eq 'denied') {
      @actual{qw(status error)} = (400, 'access_denied');
    } elsif ($state->{state} eq 'expired') {
      @actual{qw(status error)} = (400, 'expired_token');
    } elsif (($state->{state} eq 'pending' || $state->{state} eq 'approved') && $now >= $state->{expiresAtMs}) {
      $state->{state} = 'expired';
      @actual{qw(status error)} = (400, 'expired_token');
    } elsif ($state->{pollCount} >= $cases->{constants}{maximumPollRequests} || $state->{slowDownCount} >= $cases->{constants}{maximumSlowDownResponses}) {
      $state->{state} = 'revoked';
      @actual{qw(status error)} = (400, 'invalid_grant');
    } else {
      $state->{pollCount}++;
      if ($now < $state->{nextPollAtMs}) {
        $state->{slowDownCount}++;
        my $interval = $state->{intervalSeconds} + $cases->{constants}{slowDownIncrementSeconds};
        $interval = $cases->{constants}{maximumIntervalSeconds} if $interval > $cases->{constants}{maximumIntervalSeconds};
        $state->{intervalSeconds} = $interval;
        $state->{nextPollAtMs} = $now + $interval * 1000;
        @actual{qw(status error)} = (400, 'slow_down');
      } elsif ($state->{state} eq 'approved') {
        $state->{state} = 'consumed';
        $state->{familyIssuanceCount}++;
        @actual{qw(status tokenIssued)} = (200, 1);
      } else {
        $state->{nextPollAtMs} = $now + $state->{intervalSeconds} * 1000;
        @actual{qw(status error)} = (400, 'authorization_pending');
      }
    }
  } elsif (($case->{event} // '') eq 'approve') {
    if ($case->{unknownCode}) {
      @actual{qw(status code)} = (404, 'resource_not_found');
    } elsif ($state->{state} eq 'consumed' || $state->{state} eq 'revoked' || $state->{state} eq 'expired') {
      @actual{qw(status code)} = (409, 'resource_conflict');
    } elsif (($state->{state} eq 'pending' || $state->{state} eq 'approved') && $now >= $state->{expiresAtMs}) {
      $state->{state} = 'expired';
      @actual{qw(status code)} = (409, 'resource_conflict');
    } elsif ($state->{state} eq 'approved' || $state->{state} eq 'denied') {
      if ($state->{boundUserId} ne $input_user) {
        @actual{qw(status code)} = (403, 'permission_denied');
      } elsif (($state->{state} eq 'approved' && $decision eq 'approve') || ($state->{state} eq 'denied' && $decision eq 'deny')) {
        $actual{status} = 200;
      } else {
        @actual{qw(status code)} = (409, 'resource_conflict');
      }
    } else {
      $state->{state} = $decision eq 'approve' ? 'approved' : 'denied';
      $state->{boundUserId} = $input_user;
      $actual{status} = 200;
    }
  } elsif (($case->{event} // '') eq 'verify') {
    if ($case->{unknownCode}) {
      @actual{qw(status code)} = (404, 'resource_not_found');
    } else {
      if (($state->{state} eq 'pending' || $state->{state} eq 'approved') && $now >= $state->{expiresAtMs}) {
        $state->{state} = 'expired';
      }
      $actual{status} = 200;
    }
  } else {
    die 'unknown device event';
  }

  @actual{qw(state boundUserId intervalSeconds pollCount slowDownCount familyIssuanceCount)} =
    @{$state}{qw(state boundUserId intervalSeconds pollCount slowDownCount familyIssuanceCount)};
  return \%actual;
}

sub evaluate_refresh {
  my ($case) = @_;
  my $state = deep_merge($cases->{refresh}{initial}, $case->{overrides} || {});
  my $now = $cases->{baseTimeMs} + ($case->{nowOffsetMs} || 0);
  my %actual = (status => 0, error => '', newTokens => 0, secretReturned => 0);

  if (($case->{event} // '') eq 'refresh') {
    if ($state->{familyState} eq 'revoked') {
      @actual{qw(status error)} = (400, 'invalid_grant');
    } elsif ($now >= $state->{expiresAtMs}) {
      $state->{familyState} = 'expired';
      $state->{accessAccepted} = 0;
      @actual{qw(status error)} = (400, 'invalid_grant');
    } elsif ($state->{tokenState} eq 'rotated') {
      $state->{familyState} = 'revoked';
      $state->{accessAccepted} = 0;
      @actual{qw(status error)} = (400, 'invalid_grant');
    } elsif ($state->{familyState} ne 'active' || $state->{tokenState} ne 'active') {
      @actual{qw(status error)} = (400, 'invalid_grant');
    } else {
      $state->{tokenState} = 'rotated';
      $state->{generation}++;
      $state->{issuedCount}++;
      @actual{qw(status newTokens)} = (200, 1);
    }
  } elsif (($case->{event} // '') eq 'revoke') {
    $actual{status} = 200;
    if ($state->{familyState} eq 'unknown' || $state->{familyState} eq 'revoked') {
      # Accepted no-op: unknown and already-revoked tokens are indistinguishable.
    } elsif ($now >= $state->{expiresAtMs}) {
      $state->{familyState} = 'expired';
      $state->{tokenState} = 'expired';
      $state->{accessAccepted} = 0;
    } else {
      $state->{familyState} = 'revoked';
      $state->{tokenState} = 'revoked';
      $state->{accessAccepted} = 0;
      $state->{revocationCount}++;
    }
  } else {
    die 'unknown refresh event';
  }

  @actual{qw(familyState tokenState generation issuedCount revocationCount accessAccepted expiresAtMs sid)} =
    @{$state}{qw(familyState tokenState generation issuedCount revocationCount accessAccepted expiresAtMs sid)};
  return \%actual;
}

ok($cases->{syntheticVectorsOnly}, 'CLT vectors are explicitly synthetic contract models');
my $verifier = $cases->{pkce}{verifier};
is(length($verifier), 86, 'PKCE verifier is 64 bytes in unpadded base64url form');
my $challenge = encode_base64(sha256($verifier), '');
$challenge =~ tr{+/}{-_};
$challenge =~ s/=+$//;
is($challenge, $cases->{pkce}{challenge}, 'PKCE S256 challenge matches the verifier');

for my $case (@{$cases->{device}{cases}}) {
  my $actual = evaluate_device($case);
  check_expected($actual, $case->{expected}, $case->{name});
  if (($case->{event} // '') eq 'poll' && $actual->{error}) {
    my $document = {error => $actual->{error}};
    $document->{interval} = $actual->{intervalSeconds} if $actual->{error} eq 'slow_down';
    is_deeply(schema_errors($document, "$SCHEMAS/token-error-v1.schema.json"), [], "$case->{name}: OAuth error schema");
  }
}

for my $case (@{$cases->{refresh}{cases}}) {
  my $actual = evaluate_refresh($case);
  check_expected($actual, $case->{expected}, $case->{name});
}

for my $case (@{$cases->{deploymentCases}}) {
  my $status = 403;
  my $error = 'insecure_transport';
  if ($case->{https}) {
    ($status, $error) = (200, '');
  } elsif ($case->{loopback} && $case->{explicitDevelopment}) {
    ($status, $error) = (200, '');
  } elsif ($case->{flow} eq 'api-key' && !$case->{loopback} && $case->{explicitInsecure}) {
    ($status, $error) = (200, '');
  }
  check_expected({status => $status, error => $error}, $case->{expected}, $case->{name});
}

my @golden = (
  ['device-code-request-valid-v1.json', 'device-code-request-v1.schema.json'],
  ['device-code-valid-v1.json', 'device-code-v1.schema.json'],
  ['device-token-request-valid-v1.json', 'device-token-request-v1.schema.json'],
  ['device-verification-request-valid-v1.json', 'device-verification-request-v1.schema.json'],
  ['device-verification-response-valid-v1.json', 'device-verification-response-v1.schema.json'],
  ['device-approval-response-valid-v1.json', 'device-approval-response-v1.schema.json'],
  ['local-token-login-valid-v1.json', 'local-token-login-v1.schema.json'],
  ['refresh-token-request-valid-v1.json', 'refresh-token-request-v1.schema.json'],
  ['refresh-token-valid-v1.json', 'refresh-token-v1.schema.json'],
  ['token-revocation-request-valid-v1.json', 'token-revocation-request-v1.schema.json'],
  ['token-revocation-response-valid-v1.json', 'token-revocation-response-v1.schema.json'],
  ['token-response-valid-v1.json', 'token-response-v1.schema.json'],
  ['token-error-valid-v1.json', 'token-error-v1.schema.json'],
  ['access-token-valid-v1.json', 'access-token-v1.schema.json'],
  ['token-status-valid-v1.json', 'token-status-v1.schema.json'],
  ['cli-token-status-output-valid-v1.json', 'cli-token-output-v1.schema.json'],
  ['cli-token-logout-output-valid-v1.json', 'cli-token-output-v1.schema.json'],
);
for my $pair (@golden) {
  my ($fixture, $schema) = @$pair;
  is_deeply(schema_errors(slurp_json("$DIR/$fixture"), "$SCHEMAS/$schema"), [], "$fixture validates against $schema");
}

my $negative = slurp_json("$DIR/cli-token-negative-cases-v1.json");
for my $case (@{$negative->{cases}}) {
  my $errors = schema_errors($case->{document}, "$SCHEMAS/$case->{schemaFile}");
  ok(scalar(@$errors) > 0, "$case->{name}: closed schema rejects the document");
}

my $access = slurp_json("$DIR/access-token-valid-v1.json");
is($access->{header}{alg}, 'RS256', 'access token requires RS256');
is($access->{claims}{exp} - $access->{claims}{iat}, 900, 'access token default lifetime is exactly 900 seconds');
is($access->{claims}{nbf}, $access->{claims}{iat}, 'access token nbf equals iat');
is($access->{claims}{iss}, $access->{claims}{aud}, 'issuer and audience are the canonical installation URL');
ok(!exists($access->{claims}{scope}) && !exists($access->{claims}{grants}), 'access token embeds no stale authorization grants');

my $status_output = slurp_json("$DIR/cli-token-status-output-valid-v1.json");
is($status_output->{kind}, 'cli-token-status', 'CLI status output kind');
is($status_output->{state}, 'authenticated', 'CLI status output state');
ok($status_output->{authenticated} && $status_output->{secretRedacted}, 'CLI status output is authenticated and redacted');
ok(exists($status_output->{accessTokenExpiresAt}) && exists($status_output->{refreshTokenExpiresAt}), 'CLI status output includes both non-secret expiries');
my $logout_output = slurp_json("$DIR/cli-token-logout-output-valid-v1.json");
is($logout_output->{kind}, 'cli-token-logout', 'CLI logout output kind');
is($logout_output->{state}, 'logged_out', 'CLI logout output state');
ok(!$logout_output->{authenticated} && $logout_output->{secretRedacted}, 'CLI logout output is logged out and redacted');

my $device_golden = slurp_json("$DIR/device-code-valid-v1.json");
my $token_golden = slurp_json("$DIR/token-response-valid-v1.json");
my $login_golden = slurp_json("$DIR/local-token-login-valid-v1.json");
my $poll_golden = slurp_json("$DIR/device-token-request-valid-v1.json");
my @secrets = (
  $device_golden->{device_code}, $device_golden->{user_code}, $device_golden->{verification_uri_complete},
  $token_golden->{access_token}, $token_golden->{refresh_token},
  $login_golden->{password}, $poll_golden->{code_verifier},
);
for my $file (qw(token-status-valid-v1.json token-revocation-response-valid-v1.json token-error-valid-v1.json device-verification-response-valid-v1.json device-approval-response-valid-v1.json refresh-token-valid-v1.json access-token-valid-v1.json cli-token-status-output-valid-v1.json cli-token-logout-output-valid-v1.json)) {
  my $bytes = read_bytes("$DIR/$file");
  for my $index (0 .. $#secrets) {
    ok(index($bytes, $secrets[$index]) < 0, "$file contains no raw secret at protected index $index");
  }
}

my (@operations, %by_id);
for my $path (keys %{$api->{paths}}) {
  my $item = $api->{paths}{$path};
  for my $method (qw(get post put patch delete)) {
    my $operation = $item->{$method} or next;
    my $entry = {path => $path, method => $method, item => $item, operation => $operation};
    push @operations, $entry;
    $by_id{$operation->{operationId}} = $entry;
  }
}
# P2-009/ADR-0036: the translation-surface reconciliation replaced the four
# contract-only placeholder operationIds (listTranslations/getTranslation/
# putTranslation/deleteTranslation) with the seven implemented operations;
# ratified by coordinator decision in the P2-009 round-1 review. The P4-002/
# P4-003/P4-006/P4-007/P4-008 contract publications (ADR-0052/0053/0055/0056/
# 0057) then grew the registry; the ADR-0010 catch-up sync (coordinator
# decision, contract-repair round) sets the exact verified count to 72,
# matching api/openapi/v1/openapi.json.
is(scalar(@operations), 72, 'OpenAPI contains 72 operations');
is(scalar(keys %by_id), 72, 'all 72 operationIds are unique');
is($api->{'x-cli-device-token-contract'}{registryOperationCount}, 72, 'root registry count agrees');

my $adr = read_bytes("$ROOT/docs/adr/0010-openapi-paths-and-error-codes.md");
my ($registry) = $adr =~ /### Skeleton operation registry(.*?)### Error envelope/s;
my @registry_ids;
for my $line (split /\n/, $registry) {
  next unless $line =~ /^\|/;
  my @cells = split /\|/, $line;
  next unless @cells > 3;
  push @registry_ids, $cells[2] =~ /`([a-z][A-Za-z0-9]*)`/g;
}
is_deeply([sort keys %by_id], [sort @registry_ids], 'OpenAPI and ADR-0010 operation registries agree exactly');

sub parameters_for {
  my ($entry) = @_;
  my @parameters = (@{$entry->{item}{parameters} || []}, @{$entry->{operation}{parameters} || []});
  return map {
    my $parameter = $_;
    if (exists $parameter->{'$ref'}) {
      my $ref = $parameter->{'$ref'};
      die "bad parameter ref $ref" unless $ref =~ m{^#/components/parameters/(.+)$};
      $api->{components}{parameters}{$1};
    } else {
      $parameter;
    }
  } @parameters;
}

sub resolved_response {
  my ($response) = @_;
  if (exists $response->{'$ref'}) {
    my $ref = $response->{'$ref'};
    die "bad response ref $ref" unless $ref =~ m{^#/components/responses/(.+)$};
    return $api->{components}{responses}{$1};
  }
  return $response;
}

my @cli_ids = qw(createDeviceCode getDeviceVerification approveDeviceCode pollDeviceToken refreshCliToken revokeCliToken getCliTokenStatus);
for my $id (@cli_ids) {
  my $entry = $by_id{$id};
  ok($entry, "$id exists");
  next unless $entry;
  is($entry->{operation}{'x-deferred-until'}, 'P2-001', "$id is contract-only until P2-001");
  is($entry->{operation}{'x-implementation-owner'}, 'P2-001', "$id has explicit P2-001 server ownership");
  ok(!grep({ ($_->{name} // '') eq 'Idempotency-Key' } parameters_for($entry)), "$id has no Idempotency-Key parameter");
}
for my $id (qw(createDeviceCode getDeviceVerification approveDeviceCode pollDeviceToken refreshCliToken revokeCliToken)) {
  ok($by_id{$id}{operation}{'x-api008-exempt'}, "$id has an explicit narrow API-008 exemption");
}
is($by_id{getCliTokenStatus}{operation}{'x-api008-class'}, 'authenticated-read-no-idempotency-key', 'status is an authenticated read');

for my $id (qw(localLogin oidcStart oidcCallback getJwks), @cli_ids) {
  my $entry = $by_id{$id};
  for my $status (keys %{$entry->{operation}{responses}}) {
    my $response = resolved_response($entry->{operation}{responses}{$status});
    my $bytes = JSON::PP->new->canonical->encode($response);
    unlike($bytes, qr/Idempotency-Replayed|Idempotency-Payload-Hash|Idempotency-Expires-At|idempotent-replay/, "$id $status has no API-008 replay artifact");
  }
}

is($by_id{getJwks}{operation}{'x-deferred-until'}, 'P2-001', 'getJwks has an explicit Phase 2 owner/activation boundary');
is($by_id{getJwks}{operation}{'x-implementation-owner'}, 'P2-001', 'getJwks is assigned to P2-001');
is($by_id{localLogin}{operation}{'x-implementation-ownership'}{spaVariant}{owner}, 'P1-003', 'SPA localLogin remains P1-003-owned');
is($by_id{localLogin}{operation}{'x-implementation-ownership'}{cliVariant}{owner}, 'P2-001', 'CLI localLogin variant is P2-001-owned');
is($by_id{localLogin}{operation}{'x-implementation-ownership'}{cliVariant}{deferredUntil}, 'P2-001', 'CLI localLogin variant is deferred');
is($by_id{oidcStart}{operation}{'x-implementation-owner'}, 'P1-004', 'browser OIDC start remains P1-004-owned');
is($by_id{oidcCallback}{operation}{'x-implementation-owner'}, 'P1-004', 'browser OIDC callback remains P1-004-owned');
is($api->{'x-cli-device-token-contract'}{cliOwner}, 'P2-011', 'P2-011 remains the native CLI owner');
is($api->{'x-cli-device-token-contract'}{cliBoundary}, 'native-client-only-no-server-handler', 'P2-011 receives no server handler ownership');
like($api->{'x-cli-device-token-contract'}{planRatification}, qr/required-before-implementation/, 'plan ratification remains an implementation blocker');
like($api->{'x-cli-device-token-contract'}{api008}{suppliedIdempotencyKeyBehavior}, qr/reject-as-not-applicable/, 'exempt supplied keys are rejected rather than silently ignored');
ok(!$api->{'x-cli-device-token-contract'}{api008}{idempotencyKeyRequiredOnTokenPollRefreshRevoke}, 'poll/refresh/revoke never require Idempotency-Key');
ok(!$api->{'x-cli-device-token-contract'}{api008}{secretReturningReplay}, 'no exempt flow has secret-returning replay');

my $logout = $by_id{localLogout}{operation};
is($logout->{'x-deferred-until'}, 'P2-001', 'localLogout deferral is preserved');
is($logout->{'x-logout-replay'}{eligibleRevocationReason}, 'self_logout', 'localLogout narrow replay reason is preserved');
is($logout->{'x-logout-replay'}{ineligibleReasonStatus}, 403, 'localLogout ineligible reason remains 403');
is($logout->{'x-logout-replay'}{sidPayloadOrCsrfMismatchStatus}, 409, 'localLogout mismatch remains 409');
is($logout->{'x-logout-replay'}{expiredUlidStatus}, 410, 'localLogout expiry remains 410');
ok(!$logout->{'x-logout-replay'}{sessionResurrection} && !$logout->{'x-logout-replay'}{secretReturned}, 'localLogout cannot resurrect a session or return secrets');
my @logout_parameters = parameters_for($by_id{localLogout});
ok(grep({ ($_->{name} // '') eq 'Idempotency-Key' && $_->{required} } @logout_parameters), 'localLogout still requires Idempotency-Key');
ok(grep({ ($_->{name} // '') eq 'X-I18N-CSRF' && $_->{required} } @logout_parameters), 'localLogout still requires CSRF');
isnt($by_id{revokeCliToken}{operation}{operationId}, $logout->{operationId}, 'CLI logout revocation is a distinct operation from localLogout');

diag('CLT-005 CONTRACT-MODEL ONLY: synthetic schemas/state transitions are not cryptographic, running-server, plan-ratification, generated-client, or Phase implementation evidence. secretReturned tracks leakage outside the one-time issuance envelope; tokenIssued/newTokens track allowed issuance.');
done_testing();
