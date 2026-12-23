#!/usr/bin/env perl

use strict;
use warnings;
use FindBin ();
use lib "$FindBin::Bin/lib";
use Cwd qw(abs_path);
use File::Basename qw(dirname);
use File::Spec ();
use JSON::PP ();
use Test::More;
use I18N::Contract::Util qw(
  read_bytes decode_json_bytes slurp_json cjson deep_eq deep_merge sha256 parse_ndjson ndjson_body_hash
  ulid_timestamp_ms timestamp_ms canonical_query_error locale_error
);
use I18N::Contract::Schema qw(schema_errors resolve_reference load_schema_file);
use I18N::Contract::JsonSyntax qw(analyze_json_bytes);
use I18N::Contract::Semantics qw(
  snapshot_errors upsert_errors desired_errors ndjson_to_document index_snapshot
  diff_exact_replace after_errors
);
use I18N::Contract::Models qw(
  config_retention_error retention_decision record_decision sequential_replay_decision
  revision_compute weak_etag_match
);
use I18N::Contract::Apply qw(evaluate_apply_case load_contract_document);

my $ROOT = abs_path("$FindBin::Bin/../../..");
my $CONTRACT = "$ROOT/docs/contract";
my $SCHEMAS = "$CONTRACT/schemas";
my $FIXTURES = "$CONTRACT/fixtures";
my $OPENAPI = "$ROOT/api/openapi/v1/openapi.json";

sub contract_subtest {
  my ($name, $code) = @_;
  subtest $name => sub {
    my $completed = eval { $code->(); 1 };
    ok($completed, "$name completed without fatal error") or diag($@ || 'unknown fatal error');
  };
}

sub value_equal {
  my ($actual, $expected) = @_;
  return deep_eq($actual, $expected) if ref($actual) || ref($expected) ||
    JSON::PP::is_bool($actual) || JSON::PP::is_bool($expected);
  return !defined($actual) && !defined($expected) if !defined($actual) || !defined($expected);
  return $actual eq $expected;
}

sub check_expected {
  my ($actual, $expected, $label) = @_;
  for my $key (sort keys %$expected) {
    my $equal = exists($actual->{$key}) && value_equal($actual->{$key}, $expected->{$key});
    ok($equal, "$label: $key");
    if (!$equal) {
      my $actual_value = exists($actual->{$key}) ? $actual->{$key} : '<missing>';
      diag("expected $key=$expected->{$key}; actual=" . (ref($actual_value) ? '<reference>' : $actual_value));
    }
  }
}

sub model_loopback_addr {
  my ($addr) = @_;
  return 0 unless defined $addr && $addr =~ /^(.*):[0-9]+$/;
  my $host = $1;
  $host =~ s/^\[//;
  $host =~ s/\]$//;
  return 1 if lc($host) eq 'localhost';
  return 1 if $host =~ /^127\./;
  return 1 if $host eq '::1';
  return 0;
}

sub environment_alias_actual {
  my ($case, $fixture) = @_;
  my $loader = $case->{loader};
  my %canonical = %{$fixture->{productionCanonical}};
  my %aliases = %{$fixture->{productionAliases}};
  if ($loader eq 'conformance') {
    %canonical = ('I18N_CONFORMANCE_POSTGRES_DSN' => 'postgres.dsn');
    %aliases = (
      'I18N_POSTGRES_DSN' => 'I18N_CONFORMANCE_POSTGRES_DSN',
      'I18N_POSTGRES_URL' => 'I18N_CONFORMANCE_POSTGRES_DSN',
      'POSTGRES_DSN' => 'I18N_CONFORMANCE_POSTGRES_DSN',
    );
  }
  my %reserved = map { $_ => 1 } @{$fixture->{reservedNamespaces}{conformanceOnly}};
  my %selectors = map { $_ => 1 } keys %{$fixture->{productionSelectors} || {}};
  my (%effective, @warnings);
  for my $name (sort keys %{$case->{values}}) {
    my $value = $case->{values}{$name};
    if ($loader eq 'production') {
      next if $name =~ /^I18N_CONFORMANCE_/ || $name =~ /^I18N_DATASET_/ || $name eq 'POSTGRES_DSN';
      next if $reserved{$name} && !exists($aliases{$name});
      next if $selectors{$name};
    }
    my $canonical_name = exists($aliases{$name}) ? $aliases{$name} : $name;
    if (!exists($canonical{$canonical_name})) {
      return {status => 'error', code => 'unknown_environment_variable'} if $name =~ /^I18N_/;
      next;
    }
    my $target = $canonical{$canonical_name};
    if (exists($effective{$target}) && $effective{$target} ne $value) {
      return {status => 'error', code => 'environment_alias_conflict'};
    }
    $effective{$target} = $value;
    push @warnings, 'deprecated_environment_alias' if exists($aliases{$name});
  }
  # SEC-003 explicit opt-in (ADR-0024): a non-loopback listen address without
  # an explicit http.mode and without TLS material is a startup error, not a
  # silently derived mode. The model mirrors the production loader's rule so
  # the fixture, the Go loaders, and this validator agree.
  if ($loader eq 'production' && exists $effective{'http.addr'} && !model_loopback_addr($effective{'http.addr'})) {
    my $mode = $effective{'http.mode'};
    my $tls = exists $effective{'http.tls.certFile'} || exists $effective{'http.tls.keyFile'};
    if (!defined $mode && !$tls) {
      return {status => 'error', code => 'invalid_configuration'};
    }
  }
  @warnings = ('deprecated_environment_alias') if @warnings;
  return {status => 'accepted', effective => \%effective, warnings => \@warnings};
}

sub fixture_path {
  my ($base_file, $relative) = @_;
  return File::Spec->rel2abs($relative, dirname($base_file));
}

sub canonical_json_ok {
  my ($path, $label) = @_;
  my $raw = read_bytes($path);
  my $document = slurp_json($path);
  my $canonical = eval { cjson($document) };
  ok(defined($canonical) && $canonical eq $raw, "$label is exact CJSONv1 bytes");
  return $document;
}

contract_subtest 'schema documents and canonical golden fixtures' => sub {
  my @schema_files = sort glob("$SCHEMAS/*.schema.json");
  ok(@schema_files >= 17, 'published schema count is substantial');
  for my $path (@schema_files) {
    my $schema = slurp_json($path);
    is($schema->{'$schema'}, 'https://json-schema.org/draft/2020-12/schema', "$path uses JSON Schema 2020-12");
    ok($schema->{'$id'}, "$path has a stable schema ID");
  }

  my $snapshot_path = "$FIXTURES/canonical/snapshot-missing-empty-v1.json";
  my $snapshot = canonical_json_ok($snapshot_path, 'snapshot JSON');
  is_deeply(schema_errors($snapshot, "$SCHEMAS/snapshot-v1.schema.json"), [], 'snapshot JSON schema');
  is_deeply(snapshot_errors($snapshot), [], 'snapshot semantic locale/revision sets');
  is($snapshot->{namespaces}[1]{keys}[0]{values}{fr}, undef, 'missing value is null');
  is($snapshot->{namespaces}[1]{keys}[0]{values}{de}, '', 'empty value is present empty string');
  ok(exists($snapshot->{namespaces}[1]{keys}[1]{values}{en}), 'all-null key remains present');

  my ($snapshot_nd, undef, undef, $snapshot_nd_errors) =
    load_contract_document("$FIXTURES/canonical/snapshot-missing-empty-v1.ndjson", $SCHEMAS, 'snapshot');
  is_deeply($snapshot_nd_errors, [], 'snapshot NDJSON framing and record schemas');
  ok(deep_eq($snapshot_nd, $snapshot), 'snapshot JSON and NDJSON are semantically equivalent');

  my $upsert_path = "$FIXTURES/canonical/upsert-omission-v1.json";
  my $upsert = canonical_json_ok($upsert_path, 'upsert JSON');
  is_deeply(schema_errors($upsert, "$SCHEMAS/upsert-v1.schema.json"), [], 'upsert JSON schema');
  is_deeply(upsert_errors($upsert, read_bytes($upsert_path)), [], 'upsert omission and base-revision semantics');
  my ($upsert_nd, undef, undef, $upsert_nd_errors) =
    load_contract_document("$FIXTURES/canonical/upsert-omission-v1.ndjson", $SCHEMAS, 'upsert');
  is_deeply($upsert_nd_errors, [], 'upsert NDJSON framing and record schemas');
  ok(deep_eq($upsert_nd, $upsert), 'upsert JSON and NDJSON are semantically equivalent');
  ok(!exists($upsert->{items}[0]{values}{en}), 'omitted upsert locale is unchanged');
  is($upsert->{items}[0]{values}{fr}, '', 'explicit empty upsert value is not omission');

  my $exact_dir = "$FIXTURES/exact-replace";
  my $before = canonical_json_ok("$exact_dir/before-v1.json", 'exact before');
  my $desired = canonical_json_ok("$exact_dir/desired-v1.json", 'exact desired');
  my $after = canonical_json_ok("$exact_dir/after-v1.json", 'exact after');
  is_deeply(schema_errors($desired, "$SCHEMAS/desired-state-v1.schema.json"), [], 'desired-state JSON schema');
  is_deeply(desired_errors($desired, $before->{locales}, [map { $_->{slug} } @{$before->{namespaces}}]), [],
    'desired-state complete namespace/locale semantics');
  my ($desired_nd, undef, undef, $desired_nd_errors) =
    load_contract_document("$exact_dir/desired-v1.ndjson", $SCHEMAS, 'desired-state');
  is_deeply($desired_nd_errors, [], 'desired-state NDJSON framing and record schemas');
  ok(deep_eq($desired_nd, $desired), 'desired-state JSON and NDJSON are equivalent');
  is_deeply(snapshot_errors($before), [], 'before snapshot semantics');
  is_deeply(snapshot_errors($after), [], 'after snapshot semantics');
  is_deeply(after_errors($after, $desired, $before), [], 'after state exactly matches desired state');

  my $change_set = canonical_json_ok("$exact_dir/change-set-v1.json", 'change set');
  is_deeply(schema_errors($change_set, "$SCHEMAS/change-set-v1.schema.json"), [], 'change-set schema');
  my $receipt = canonical_json_ok("$exact_dir/receipt-v1.json", 'receipt');
  is_deeply(schema_errors($receipt, "$SCHEMAS/receipt-v1.schema.json"), [], 'receipt schema');
  is(timestamp_ms($receipt->{expiresAt}) - timestamp_ms($receipt->{issuedAt}), 900000,
    'receipt validity is exactly 15 minutes');
  ok(!exists($receipt->{source}) && !exists($receipt->{sourceContentRevision}),
    'exact-replace receipt has no source revision');

  my $unknown = slurp_json("$exact_dir/desired-unknown-field-invalid-v1.json");
  ok(grep({ /unknown field/ } @{schema_errors($unknown, "$SCHEMAS/desired-state-v1.schema.json")}),
    'unknown desired-state field is rejected');
  my $omitted_namespace = slurp_json("$exact_dir/desired-omitted-namespace-invalid-v1.json");
  ok(grep({ /namespace_required/ } @{desired_errors($omitted_namespace, $before->{locales}, ['empty', 'web'])}),
    'omitted namespace is a semantic validation error');
  my $omitted_locale = slurp_json("$exact_dir/desired-omitted-locale-invalid-v1.json");
  ok(grep({ /locale_required/ } @{desired_errors($omitted_locale, $before->{locales}, ['empty', 'web'])}),
    'omitted locale is a semantic validation error');
  my (undef, undef, undef, $duplicate_errors, $duplicate_code) =
    load_contract_document("$exact_dir/desired-duplicate-key-invalid-v1.ndjson", $SCHEMAS, 'desired-state');
  is($duplicate_code, 'duplicate_key', 'duplicate NDJSON key has a stable error code');

  my $convenience_schema = "$SCHEMAS/locale-json-convenience-v1.schema.json";
  my $convenience = slurp_json("$FIXTURES/canonical/locale-json-convenience-v1.json");
  is_deeply(schema_errors($convenience, $convenience_schema), [], 'namespace-safe convenience export schema');
  ok(!exists($convenience->{fr}{web}{'a.literal'}), 'convenience export omits missing values');
  is($convenience->{de}{web}{'a.literal'}, '', 'convenience export preserves empty values');
  is($convenience->{en}{web}{'a.literal'}, 'Hello', 'convenience dotted key remains a literal sibling key');
  my $duplicates = slurp_json("$FIXTURES/canonical/locale-json-duplicate-namespaces-v1.json");
  is_deeply(schema_errors($duplicates, $convenience_schema), [], 'cross-namespace duplicate-key golden schema');
  isnt($duplicates->{en}{web}{shared}, $duplicates->{en}{other}{shared},
    'same key in different namespaces cannot collide');
  for my $namespace (qw(web other)) {
    ok(exists($duplicates->{en}{$namespace}{a}) && exists($duplicates->{en}{$namespace}{'a.b'}),
      "literal a and a.b coexist without expansion in $namespace");
  }
  my $nested = slurp_json("$FIXTURES/canonical/locale-json-nested-dot-invalid-v1.json");
  ok(scalar(@{schema_errors($nested, $convenience_schema)}) > 0,
    'nested-object dotted-key expansion is rejected');

  my $error_registry = slurp_json("$CONTRACT/error-codes-v1.json");
  my %error_registry = map { $_->{code} => $_ } @{$error_registry->{errors}};
  for my $path (sort glob("$FIXTURES/errors/*.json")) {
    my $error = canonical_json_ok($path, "error fixture $path");
    is_deeply(schema_errors($error, "$SCHEMAS/error-v1.schema.json"), [], "error schema $path");
    my $code = $error->{error}{code};
    ok(exists($error_registry{$code}), "error code $code is registered");
    if (exists $error_registry{$code}) {
      is($error->{error}{status}, $error_registry{$code}{status}, "error status matches registry for $code");
      ok(value_equal($error->{error}{retryable}, $error_registry{$code}{retryable}),
        "error retryable matches registry for $code");
      if ($error_registry{$code}{retryAfterRequired}) {
        ok(exists($error->{error}{retryAfterSeconds}), "retryAfterSeconds is present for $code");
      }
    }
  }
};

contract_subtest 'negative canonical and framing inputs' => sub {
  my $dir = "$FIXTURES/canonical";
  for my $case (
    ['malformed-json-v1.json', 'invalid_json'],
    ['duplicate-object-name-v1.json', 'duplicate_key'],
  ) {
    my ($file, $expected) = @$case;
    my (undef, $code) = analyze_json_bytes(read_bytes("$dir/$file"));
    is($code, $expected, "$file returns $expected");
  }
  my $hex = read_bytes("$dir/invalid-utf8-v1.hex");
  chomp $hex;
  my (undef, $utf8_code) = analyze_json_bytes(pack('H*', $hex));
  is($utf8_code, 'invalid_json', 'invalid UTF-8 is rejected before JSON parsing');

  my ($versioned, $version_code) = analyze_json_bytes(read_bytes("$dir/invalid-schema-version-v1.json"));
  is($version_code, undef, 'schema-version fixture is syntactically valid JSON');
  ok(grep({ /const/ } @{schema_errors($versioned, "$SCHEMAS/desired-state-v1.schema.json")}),
    'unsupported schemaVersion is rejected by the closed schema');

  my $number_raw = read_bytes("$dir/noncanonical-number-v1.json");
  my $number_doc = slurp_json("$dir/noncanonical-number-v1.json");
  ok(cjson($number_doc) ne $number_raw, 'exponent-form number is not CJSONv1 bytes');

  my $valid_ndjson = read_bytes("$dir/snapshot-missing-empty-v1.ndjson");
  my $no_lf = $valid_ndjson;
  chop $no_lf;
  my $crlf = $valid_ndjson;
  $crlf =~ s/\n/\r\n/g;
  my $blank = $valid_ndjson;
  $blank =~ s/\n/\n\n/;
  my $spacing = $valid_ndjson;
  $spacing =~ s/^\{/\{ /;
  for my $case (
    ['missing final LF', $no_lf],
    ['CRLF framing', $crlf],
    ['blank record', $blank],
    ['noncanonical record spacing', $spacing],
  ) {
    my ($name, $bytes) = @$case;
    my $records = eval { parse_ndjson($bytes) };
    ok(!$records && $@, "NDJSON rejects $name");
  }
  my $lowercase = lc '01MAAYBR000000000000000000';
  my $parsed = eval { ulid_timestamp_ms($lowercase) };
  ok(!$parsed && $@, 'lowercase ULID is rejected rather than normalized');
};

contract_subtest 'ADR-0018 result naming and environment aliases' => sub {
  my $compatibility_file = "$FIXTURES/compatibility/result-expired-mapping-v1.json";
  my $compatibility = slurp_json($compatibility_file);
  my $mappings = slurp_json(fixture_path($compatibility_file, $compatibility->{mappingFile}));
  my $mapping = $mappings->{fields}[0];
  is($mapping->{logicalName}, 'result_expired', 'logical requirement spelling remains result_expired');
  is($mapping->{canonicalName}, 'resultExpired', 'canonical public spelling is resultExpired');
  is($mapping->{stableCliJson}, 'resultExpired', 'stable CLI JSON shares canonical spelling');
  is($mapping->{stableCliNdjson}, 'resultExpired', 'stable CLI NDJSON shares canonical spelling');
  ok(!$mapping->{snakeCaseAliasAccepted} && !$mapping->{dualSpellingResponseAllowed},
    'snake-case alias and dual-spelling responses are forbidden');
  is($compatibility->{humanLabel}, 'result_expired=true', 'human/table label is presentation only');
  for my $response (@{$compatibility->{responses}}) {
    my $document = slurp_json(fixture_path($compatibility_file, $response->{file}));
    ok(exists($document->{resultExpired}) &&
      value_equal($document->{resultExpired}, $response->{expectedCanonicalValue} ? JSON::PP::true : JSON::PP::false),
      "$response->{name} contains canonical resultExpired");
    my ($snake, $dual) = (0, 0);
    my $walk;
    $walk = sub {
      my ($value) = @_;
      if (ref($value) eq 'HASH') {
        $snake++ if exists($value->{result_expired});
        $dual++ if exists($value->{result_expired}) && exists($value->{resultExpired});
        $walk->($_) for values %$value;
      } elsif (ref($value) eq 'ARRAY') {
        $walk->($_) for @$value;
      }
    };
    $walk->($document);
    is($snake, 0, "$response->{name} contains no result_expired property");
    is($dual, 0, "$response->{name} never contains both spellings");
  }

  my $alias_file = "$FIXTURES/config/environment-aliases-v1.json";
  my $aliases = slurp_json($alias_file);
  for my $case (@{$aliases->{cases}}) {
    my $actual = environment_alias_actual($case, $aliases);
    check_expected($actual, $case->{expected}, "environment alias $case->{name}");
  }
};

contract_subtest 'canonical hashes and exact-replace diff' => sub {
  for my $vector_file (sort glob("$FIXTURES/idempotency/hash-*.json")) {
    my $vector = slurp_json($vector_file);
    my $body_hash;
    if ($vector->{bodyMediaType} eq 'none') {
      ok(!defined($vector->{bodyFile}), "$vector_file no-body vector has no body file");
      $body_hash = sha256('');
    } else {
      my $body_path = fixture_path($vector_file, $vector->{bodyFile});
      my $raw = read_bytes($body_path);
      if ($vector->{bodyMediaType} =~ /ndjson/) {
        my $records = parse_ndjson($raw);
        is(scalar(@$records), $vector->{envelope}{body}{recordCount}, "$vector_file record count");
        $body_hash = ndjson_body_hash($records);
      } elsif ($vector->{bodyMediaType} eq 'application/json') {
        my $document = decode_json_bytes($raw);
        my $canonical = cjson($document);
        ok($canonical ne $raw, "$vector_file ordinary JSON input need not be canonical bytes");
        $body_hash = sha256($canonical);
        is(sha256(cjson(decode_json_bytes($canonical))), $body_hash,
          "$vector_file parsed-body canonicalization is stable across JSON spelling");
      } else {
        my $document = decode_json_bytes($raw);
        is(cjson($document), $raw, "$vector_file body is canonical");
        $body_hash = sha256($raw);
      }
    }
    is($body_hash, $vector->{expectedBodySha256}, "$vector_file body hash");
    is($vector->{envelope}{body}{payloadSha256}, $body_hash, "$vector_file envelope body hash");
    is_deeply(schema_errors($vector->{envelope}, "$SCHEMAS/idempotency-request-v1.schema.json"), [],
      "$vector_file envelope schema");
    is(canonical_query_error($vector->{envelope}{target}{query}), undef, "$vector_file query canonicalization");
    is(sha256(cjson($vector->{envelope})), $vector->{expectedPayloadHash}, "$vector_file payload hash");

    my $changed = deep_merge($vector->{envelope}, { target => { query => { locale => ['en'] } } });
    ok(sha256(cjson($changed)) ne $vector->{expectedPayloadHash}, "$vector_file includes filters in hash");
    my $target_changed = deep_merge($vector->{envelope}, { target => { path => { environment => 'other' } } });
    ok(sha256(cjson($target_changed)) ne $vector->{expectedPayloadHash}, "$vector_file includes target in hash");
    if (exists $vector->{envelope}{receipt}) {
      my $receipt_changed = deep_merge($vector->{envelope}, { receipt => 'r1_BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB' });
      ok(sha256(cjson($receipt_changed)) ne $vector->{expectedPayloadHash}, "$vector_file includes receipt in hash");
    }
  }

  my $dir = "$FIXTURES/exact-replace";
  my $before = slurp_json("$dir/before-v1.json");
  my $desired = slurp_json("$dir/desired-v1.json");
  my $desired_hash = sha256(cjson($desired));
  my ($generated, $counts) = diff_exact_replace($before, $desired, $desired_hash);
  my $golden = slurp_json("$dir/change-set-v1.json");
  ok(deep_eq($generated, $golden), 'generated change set equals golden change set');
  my $apply_cases = slurp_json("$dir/apply-contract-cases-v1.json");
  ok(deep_eq($counts, $apply_cases->{expectedChangeCounts}), 'generated change counts equal golden counts');
  is(sha256(cjson($generated)), slurp_json("$dir/receipt-v1.json")->{changeSetHash}, 'receipt change-set hash');
  is($desired_hash, slurp_json("$dir/receipt-v1.json")->{desiredPayloadHash}, 'receipt desired-payload hash');

  my $after_index = index_snapshot(slurp_json("$dir/after-v1.json"));
  ok(!exists($after_index->{web}{'delete.me'}), 'omitted key is deleted after apply');
  ok(exists($after_index->{web}{'all-missing'}), 'all-null key remains present after apply');
  ok(deep_eq($after_index->{web}{'all-missing'}{values}, { de => undef, en => undef, fr => undef }),
    'all-null key has three missing cells');
  is($after_index->{web}{'a.literal'}{values}{de}, '', 'empty and missing remain distinct after apply');
  ok(!defined($after_index->{web}{'a.literal'}{values}{fr}), 'missing remains null after apply');
};

contract_subtest 'API-008 scope, replay, and sequential request models' => sub {
  diag('SEQUENTIAL CONTRACT MODELS ONLY: these Perl evaluations do not prove goroutine concurrency, single-flight timing, database isolation, or outbox behavior; the Go harness owns that evidence.');
  my $defaults = slurp_json("$CONTRACT/defaults-v1.json");
  my $file = "$FIXTURES/idempotency/decision-cases-v1.json";
  my $cases = slurp_json($file);
  for my $case (@{$cases->{cases}}) {
    my $actual = record_decision($case->{request}, $cases->{records}, $defaults);
    check_expected($actual, $case->{expected}, $case->{name});
  }
  for my $case (@{$cases->{sequentialCases}}) {
    my $actual = sequential_replay_decision($case->{requests}, $defaults);
    check_expected($actual, $case->{expected}, $case->{name});
  }

  my $first = slurp_json("$FIXTURES/idempotency/secret-first-response-v1.json");
  my $replay = slurp_json("$FIXTURES/idempotency/secret-replay-response-v1.json");
  is_deeply(schema_errors($first, "$SCHEMAS/mutation-result-v1.schema.json"), [], 'first secret response schema');
  is_deeply(schema_errors($replay, "$SCHEMAS/idempotent-replay-v1.schema.json"), [], 'secret replay schema');
  ok($first->{result}{secret}, 'first response contains its one-time test secret');
  ok(!exists($replay->{summary}{secret}), 'replay has no secret field');
  ok($replay->{summary}{secretRedacted}, 'replay marks secret redaction');
  my $replay_raw = read_bytes("$FIXTURES/idempotency/secret-replay-response-v1.json");
  ok(index($replay_raw, $first->{result}{secret}) < 0, 'known secret value is absent from replay bytes');
  my $walk;
  $walk = sub {
    my ($value) = @_;
    if (ref($value) eq 'HASH') {
      for my $key (keys %$value) {
        ok($key !~ /^(?:secret|password|token|credential)$/i, "replay key $key is non-secret") if $key =~ /secret|password|token|credential/i;
        $walk->($value->{$key});
      }
    } elsif (ref($value) eq 'ARRAY') {
      $walk->($_) for @$value;
    }
  };
  $walk->($replay);
  ok(length(cjson($replay->{summary})) <= $defaults->{idempotency}{summaryMaxBytes}, 'replay summary is bounded');

  for my $name (qw(own-commit-replay-v1.json job-result-expired-replay-v1.json recorded-failure-replay-v1.json)) {
    my $document = canonical_json_ok("$FIXTURES/idempotency/$name", $name);
    is_deeply(schema_errors($document, "$SCHEMAS/idempotent-replay-v1.schema.json"), [], "$name schema");
    if ($document->{originalStatus} >= 400) {
      ok(exists($document->{failure}), "$name records its bounded failure code");
    } else {
      ok(!exists($document->{failure}), "$name successful replay has no failure object");
    }
  }
  my $failure_replay = slurp_json("$FIXTURES/idempotency/recorded-failure-replay-v1.json");
  is($failure_replay->{originalStatus}, 409, 'recorded domain failure retains original HTTP status');
  is($failure_replay->{failure}{code}, 'revision_conflict', 'recorded domain failure retains stable error code');
  ok(slurp_json("$FIXTURES/idempotency/job-result-expired-replay-v1.json")->{resultExpired},
    'job-result-expired replay sets resultExpired');
};

contract_subtest 'ADR-0019 recovery and outbox state models' => sub {
  my $file = "$FIXTURES/idempotency/recovery-cases-v1.json";
  my $cases = slurp_json($file);
  my $contract = slurp_json(fixture_path($file, $cases->{contractFile}));
  like($contract->{adr}, qr/^ADR-0019 sections 2\x{2013}4$/, 'recovery contract cites controlling ADR-0019');
  is_deeply($contract->{idempotency}{states}, [qw(running completed recovery_required aborted)],
    'durable idempotency recovery states match ADR-0019');
  ok($contract->{idempotency}{ownership}{bootEpochRequired} &&
    $contract->{idempotency}{ownership}{ownerEpochRequired}, 'boot-epoch ownership fencing is required');
  is($contract->{idempotency}{reconciliation}{timeoutIsEvidenceOfSuccess}, JSON::PP::false,
    'timeout never proves success');
  is_deeply($contract->{implementationOwnership}{tasks}, ['P2-001', 'P7-005'],
    'later durable implementation ownership is explicit');

  for my $case (@{$cases->{cases}}) {
    my $actual = {
      state => $case->{state}, executionStarts => 0, providerCalls => 0,
    };
    my $event = $case->{event};
    if ($event eq 'retry') {
      if ($case->{payloadMismatch}) {
        @{$actual}{qw(decision status code)} = ('http_error', 409, 'idempotency_payload_mismatch');
      } elsif ($case->{state} eq 'running') {
        $actual->{decision} = 'wait';
      } elsif ($case->{state} eq 'recovery_required') {
        @{$actual}{qw(decision status code)} = ('http_error', 503, 'idempotency_recovery_required');
      } else {
        @{$actual}{qw(decision status)} = ('replay', $case->{originalStatus});
      }
    } elsif ($event eq 'owner_crash') {
      $actual->{state} = 'recovery_required';
      @{$actual}{qw(decision status code)} = ('http_error', 503, 'idempotency_recovery_required');
    } elsif ($event eq 'durable_outcome') {
      if ($case->{ownerEpoch} ne $case->{currentBootEpoch}) {
        $actual->{state} = 'recovery_required';
        @{$actual}{qw(decision status code)} = ('http_error', 503, 'idempotency_recovery_required');
      } else {
        $actual->{state} = 'completed';
        @{$actual}{qw(decision status)} = ('recorded', $case->{originalStatus});
      }
    } elsif ($event eq 'reconcile') {
      my %allowed = map { $_ => 1 } @{$contract->{idempotency}{reconciliation}{allowedEvidence}};
      if ($case->{evidenceProvesOutcome} && $allowed{$case->{evidence}}) {
        $actual->{state} = 'completed';
        @{$actual}{qw(decision status)} = ('replay', $case->{originalStatus});
      } elsif ($case->{evidenceProvesNoOutcome} && $allowed{$case->{evidence}}) {
        $actual->{state} = 'aborted';
        @{$actual}{qw(decision status)} = ('replay', $case->{originalStatus});
      } else {
        $actual->{state} = 'recovery_required';
        @{$actual}{qw(decision status code)} = ('http_error', 503, 'idempotency_recovery_required');
      }
    }
    check_expected($actual, $case->{expected}, $case->{name});
    ok(!($case->{state} eq 'recovery_required' && $actual->{state} eq 'running'),
      "$case->{name}: recovery never automatically returns to running");
  }

  for my $case (@{$cases->{outboxCases}}) {
    my $actual = {state => $case->{state}};
    if ($case->{event} eq 'restart') {
      $actual->{delivery} = 'relay_after_commit';
    } elsif ($case->{event} eq 'compact') {
      $actual->{state} = 'compacted';
      $actual->{earliestReplayableSequence} = $case->{earliestReplayableSequence};
    } elsif ($case->{event} eq 'read') {
      $actual->{delivery} = $case->{requestedSequence} < $case->{earliestReplayableSequence}
        ? 'atomic_snapshot_resync' : 'replay';
    }
    check_expected($actual, $case->{expected}, $case->{name});
  }
  diag('RECOVERY CONTRACT-MODEL ONLY: no durable owner, provider, database, outbox, TR-005, TR-009, or Phase implementation is claimed.');
};

contract_subtest 'retention and clock boundaries' => sub {
  my $defaults = slurp_json("$CONTRACT/defaults-v1.json");
  my $file = "$FIXTURES/idempotency/retention-cases-v1.json";
  my $cases = slurp_json($file);
  is(ulid_timestamp_ms($cases->{ulid}), $cases->{ulidTimestampMs}, 'ULID timestamp decoding');
  is($defaults->{retention}{idempotencySeconds}, 34560000, '400-day idempotency default');
  is($defaults->{retention}{jobResultSeconds}, 2592000, '30-day job-result default');
  is($defaults->{retention}{receiptValiditySeconds}, 900, 'fixed 15-minute receipt default');
  ok($defaults->{retention}{receiptValidityFixed}, 'receipt validity is not configurable');

  for my $case (@{$cases->{configurationCases}}) {
    my $error = config_retention_error($defaults->{retention}, $case->{idempotencySeconds}, $case->{jobResultSeconds});
    if ($case->{valid}) {
      is($error, undef, "$case->{name} accepted");
    } else {
      is($error, $case->{error}, "$case->{name} rejected");
    }
  }
  for my $case (@{$cases->{cases}}) {
    my $merged = deep_merge($cases->{modelDefaults}, $case);
    my ($actual, $diagnostics) = retention_decision($merged, $cases->{ulidTimestampMs}, $defaults);
    check_expected($actual, $case->{expected}, $case->{name});
  }
};

contract_subtest 'direct job expiry versus API-008 replay boundaries' => sub {
  my $file = "$FIXTURES/idempotency/job-expiry-boundaries-v1.json";
  my $cases = slurp_json($file);
  for my $case (@{$cases->{cases}}) {
    my $config = deep_merge($cases->{defaults}, $case);
    my $now = $cases->{ulidTimestampMs} + $config->{nowOffsetMs};
    my $i = $cases->{ulidTimestampMs} + $config->{idempotencySeconds} * 1000;
    my $j = $cases->{ulidTimestampMs} + $config->{jobCreatedOffsetMs} + $config->{jobResultSeconds} * 1000;
    my $actual = {};
    $actual->{directGet} = $now >= $j
      ? {status => 410, code => 'job_result_expired'}
      : {status => 200, resultExpired => JSON::PP::false};
    for my $operation (qw(startTranslationJob cancelTranslationJob)) {
      if ($now >= $i) {
        $actual->{$operation} = {status => 410, code => 'idempotency_key_expired'};
      } else {
        $actual->{$operation} = {
          status => $operation eq 'startTranslationJob' ? 202 : 200,
          resultExpired => $now >= $j ? JSON::PP::true : JSON::PP::false,
        };
      }
    }
    for my $operation (qw(directGet startTranslationJob cancelTranslationJob)) {
      check_expected($actual->{$operation}, $case->{expected}{$operation}, "$case->{name}: $operation");
    }
    is($config->{recordState} || $cases->{recordState}, 'completed-matching-api008-record',
      "$case->{name}: model assumes a matching completed record, not a fresh execution");
    diag("$case->{name}: executionStarts=0 providerCalls=0 for every direct/replay boundary branch");
  }
};

contract_subtest 'exact-replace apply, rollback, and retry matrix' => sub {
  my $dir = "$FIXTURES/exact-replace";
  my $file = "$dir/apply-contract-cases-v1.json";
  my $cases = slurp_json($file);
  for my $case (@{$cases->{cases}}) {
    my $merged = deep_merge($cases->{modelDefaults}, $case);
    my ($actual, $diagnostics) = evaluate_apply_case($merged, $dir, $SCHEMAS);
    my $expected = deep_merge({}, $case->{expected});
    delete $expected->{assertions};
    check_expected($actual, $expected, $case->{name});
    if ($case->{name} eq 'successful_apply_create_modify_delete_missing_empty_and_omitted_key') {
      ok(deep_eq($diagnostics->{counts}, $cases->{expectedChangeCounts}), 'successful apply change counts');
      ok(deep_eq($diagnostics->{changeSet}, slurp_json("$dir/change-set-v1.json")), 'successful apply change set');
      is($diagnostics->{desiredHash}, slurp_json("$dir/receipt-v1.json")->{desiredPayloadHash}, 'successful apply desired hash');
    }
  }
  my ($success_case) = grep { $_->{name} eq 'successful_apply_create_modify_delete_missing_empty_and_omitted_key' } @{$cases->{cases}};
  my ($replay_case) = grep { $_->{name} eq 'same_key_payload_replays_after_own_commit_and_receipt_staging_cleanup' } @{$cases->{cases}};
  my ($first) = evaluate_apply_case(deep_merge($cases->{modelDefaults}, $success_case), $dir, $SCHEMAS);
  my ($second) = evaluate_apply_case(deep_merge($cases->{modelDefaults}, $replay_case), $dir, $SCHEMAS);
  my $sequential_actual = {
    httpStatuses => [$first->{httpStatus}, $second->{httpStatus}],
    executionStarts => $first->{executionStarts} + $second->{executionStarts},
    writeAttempts => $first->{writeAttempts} + $second->{writeAttempts},
    committedWrites => $first->{committedWrites} + $second->{committedWrites},
    outboxEvents => $first->{outboxEvents} + $second->{outboxEvents},
    replayedByCaller => [$first->{replayed}, $second->{replayed}],
    afterFile => $second->{afterFile},
  };
  check_expected($sequential_actual, $cases->{sequentialReplayCase}{expected}, $cases->{sequentialReplayCase}{name});
};

contract_subtest 'exact-byte ETag v1 response model (contract-model evidence only)' => sub {
  my $file = "$FIXTURES/revisions/revision-cases-v1.json";
  my $cases = slurp_json($file);
  is($cases->{status}, 'superseded-expectations-not-acceptance-evidence',
    'old same-ETag/304 expectations are explicitly not acceptance evidence');
  like($cases->{blocker}{adr}, qr/ADR-0019 section 5 controls.*ADR-0017 ETag v2 is withdrawn/,
    'controlling ADR-0019 exact-byte v1 rule and withdrawn v2 are named');
  like($cases->{blocker}{reason}, qr/structureRevision.*representationSha256/,
    'active rule explains embedded-revision exact-byte hashing');

  my $base_bytes = read_bytes(fixture_path($file, $cases->{base}{representationFile}));
  my $base = revision_compute($cases->{base}, $base_bytes);
  my $reorder_bytes = $base_bytes;
  $reorder_bytes =~ s/"structureRevision":"7"/"structureRevision":"8"/;
  isnt($reorder_bytes, $base_bytes, 'reorder actually changes embedded body bytes');
  my $reordered = revision_compute(deep_merge($cases->{base}, {structureRevision => '8'}), $reorder_bytes);
  isnt($reordered->{representationSha256}, $base->{representationSha256},
    'reorder changes exact representation hash');
  isnt($reordered->{strongEtag}, $base->{strongEtag}, 'reorder changes exact-byte ETag');
  is($reordered->{exportStructureHash}, $base->{exportStructureHash},
    'environment-only reorder leaves exportStructureHash unchanged');

  my $base_response = {
    status => 200,
    headers => {
      'Content-Revision' => $cases->{base}{contentRevision},
      'Structure-Revision' => $cases->{base}{structureRevision},
      'Export-Structure-Hash' => $base->{exportStructureHash},
      ETag => $base->{strongEtag},
      Vary => 'Accept, Accept-Encoding',
    },
    body => $base_bytes,
  };
  my $reorder_headers = {
    'Content-Revision' => $cases->{base}{contentRevision},
    'Structure-Revision' => '8',
    'Export-Structure-Hash' => $reordered->{exportStructureHash},
    ETag => $reordered->{strongEtag},
    Vary => 'Accept, Accept-Encoding',
  };
  my $reorder_response = {
    status => weak_etag_match($base_response->{headers}{ETag}, $reordered->{strongEtag}) ? 304 : 200,
    headers => $reorder_headers,
    body => $reorder_bytes,
  };
  is($reorder_response->{status}, 200, 'old validator after reorder receives 200');
  is($reorder_response->{headers}{'Structure-Revision'}, '8', '200 emits current structure metadata');
  is($reorder_response->{body}, $reorder_bytes, '200 body is the new exact representation bytes');
  is(sha256($reorder_response->{body}), $reordered->{representationSha256},
    '200 body hash and representation hash are coherent');

  my $current_validator_response = {
    status => weak_etag_match($reorder_response->{headers}{ETag}, $reordered->{strongEtag}) ? 304 : 200,
    headers => $reorder_headers,
    body => '',
  };
  is($current_validator_response->{status}, 304, 'new current validator may receive 304');
  is($current_validator_response->{body}, '', '304 has no body');
  is($current_validator_response->{headers}{'Structure-Revision'}, '8', '304 emits current structure metadata');
  for my $response ($base_response, $reorder_response, $current_validator_response) {
    for my $header (qw(Content-Revision Structure-Revision Export-Structure-Hash ETag Vary)) {
      ok(exists($response->{headers}{$header}), "response tuple emits $header");
    }
  }
  diag('EXACT-BYTE V1 CONTRACT-MODEL EVIDENCE ONLY: no running-server, gzip, incarnation/ABA, database, or ETag v2 acceptance is claimed.');
};

contract_subtest 'language catalog, defaults, and benchmark profile' => sub {
  my $catalog_path = "$CONTRACT/language-catalog-v1.json";
  my $catalog = slurp_json($catalog_path);
  is_deeply(schema_errors($catalog, "$SCHEMAS/language-catalog-v1.schema.json"), [], 'language catalog schema');
  my %languages;
  for my $language (@{$catalog->{languages}}) {
    ok(!$languages{$language->{locale}}++, "unique catalog locale $language->{locale}");
    is(locale_error($language->{locale}), undef, "catalog locale grammar $language->{locale}");
    ok(length($language->{googleTranslateCode}) > 0, "Google mapping $language->{locale}");
    $languages{$language->{locale}} = $language;
  }
  is($languages{nb}{googleTranslateCode}, 'no', 'Norwegian Bokmål alias mapping');

  my $defaults = slurp_json("$CONTRACT/defaults-v1.json");
  is(config_retention_error($defaults->{retention}, $defaults->{retention}{idempotencySeconds},
    $defaults->{retention}{jobResultSeconds}), undef, 'default retention ordering is valid');
  my $profile = slurp_json("$CONTRACT/benchmark-profile-v1.json");
  my $shape = $profile->{shape};
  is($shape->{applications} * $shape->{environmentsPerApplication} * $shape->{namespacesPerApplication} *
    $shape->{keysPerNamespacePerEnvironment} * $shape->{localesPerApplication}, 20000000, 'reference total values');
  is($shape->{namespacesPerApplication} * $shape->{keysPerNamespacePerEnvironment} * $shape->{localesPerApplication},
    $shape->{valuesPerEnvironment}, 'reference values per environment');
  is($shape->{keysPerNamespacePerEnvironment} * $shape->{localesPerApplication}, $shape->{valuesPerNamespaceRead},
    'reference namespace read values');
  is(scalar(@{$profile->{localesInOrder}}), 20, 'benchmark locale count');
  is(scalar(@{$profile->{localesInOrder}}) - 1, $profile->{targetLocaleCount}, 'benchmark target locale count');
  is(10000 * $profile->{targetLocaleCount}, 190000, 'large fake-provider result count');
  for my $locale (@{$profile->{localesInOrder}}) {
    ok($languages{$locale}, "benchmark locale $locale is cataloged");
  }
  for my $kind (qw(valueLengthDistribution keyLengthDistribution)) {
    my $sum = 0;
    my %covered;
    for my $bucket (@{$profile->{$kind}}) {
      $sum += $bucket->{sharePercent};
      $covered{$_}++ for $bucket->{digestBucketMin} .. $bucket->{digestBucketMax};
      is($bucket->{modulus}, $bucket->{lengthMax} - $bucket->{lengthMin} + 1, "$kind modulus range");
    }
    is($sum, 100, "$kind shares total 100 percent");
    is_deeply([sort { $a <=> $b } keys %covered], [0 .. 99], "$kind covers every digest bucket");
    ok(!grep({ $_ > 1 } values %covered), "$kind buckets do not overlap");
  }
  my $load = $profile->{sustainedLoad};
  is($load->{requestsPerOneSecondInterval} / $load->{apiKeySubjects}, $defaults->{rateLimits}{perSubject}{perSecond},
    'benchmark per-subject offered load fits general bucket');
  ok($load->{requestsPerOneSecondInterval} * 0.95 / $load->{apiKeySubjects} <= $defaults->{rateLimits}{exportPerSubject}{perSecond},
    'benchmark export load fits export bucket');
  ok($load->{requestsPerOneSecondInterval} <= $defaults->{rateLimits}{globalHttp}{perSecond},
    'benchmark global load has headroom');
  ok($load->{webSocketClients} <= $defaults->{concurrency}{globalWebSockets} &&
    $load->{webSocketsPerSubject} <= $defaults->{concurrency}{webSocketsPerSubject}, 'benchmark WebSockets fit limits');
  my $revision_fixture_file = "$FIXTURES/benchmark/profile-revision-v1.json";
  ok(-s $revision_fixture_file, 'final atomic profile revision fixture is present');
  my $revision_fixture = slurp_json($revision_fixture_file);
  is(abs_path(fixture_path($revision_fixture_file, $revision_fixture->{profileFile})),
    abs_path("$CONTRACT/benchmark-profile-v1.json"), 'revision fixture points to the normative profile');
  is($profile->{profileVersion}, $revision_fixture->{profileVersion}, 'profile version matches the final revision fixture');
  is(sha256(read_bytes("$CONTRACT/benchmark-profile-v1.json")), $revision_fixture->{profileSha256},
    'final atomic profile SHA-256 is pinned and any later edit fails validation');
  is($profile->{revision}{supersedes}, '2026-12-21', 'profile revision supersedes the contradictory ordinal rule');
  is($profile->{revision}{reviewStatus}, $revision_fixture->{reviewStatus},
    'profile and revision fixture agree on confirmed review status');
  is($profile->{revision}{reviewStatus}, 'arithmetic-reviewed-coordination-confirmed',
    'corrected coordination arithmetic is confirmed');
  like($profile->{revision}{arithmeticCorrection}, qr/3420000.*144000/,
    'revision records corrected read/metadata totals');
  like($profile->{revision}{arithmeticCorrection}, qr/34200\/1440 values are withdrawn/,
    'earlier undercounted values are explicitly withdrawn');
  for my $owner (qw(ADR runner adapter dataset)) {
    ok(exists($profile->{revision}{migrationOwners}{$owner}), "migration note exists for $owner");
    ok(exists($revision_fixture->{acknowledgement}{migrationNotes}{$owner}),
      "final hash migration note exists for $owner");
  }
  is($revision_fixture->{acknowledgement}{status}, 'pending-runner-adapter-dataset-owner-acknowledgement',
    'profile edit pause remains explicit until downstream owners acknowledge the final hash');
  my $super = $load->{superblock};
  is($super->{requestCount}, 1000, 'allocation uses a 1000-request superblock');
  is($super->{subjectCount}, 10, 'superblock contains ten subjects');
  is($super->{requestsPerSubject}, 100, 'each subject has 100 requests per superblock');
  is($load->{subjectAssignment}, 'globalRequestOrdinal % 10', 'subject assignment remains unchanged');
  ok(!exists($load->{hundredRequestBlock}), 'contradictory global 100-request operation rule is removed');
  my (%super_totals, %subject_totals, %operation_ordinals);
  my $subject_mismatch = 0;
  for my $global (0 .. 999) {
    my $subject = $global % 10;
    my $subject_request = int(($global % 1000) / 10);
    my ($type, $operation_ordinal);
    if ($subject_request <= 94) {
      $type = 'canonicalNamespaceReads';
      $operation_ordinal = $subject_request * 10 + $subject;
    } elsif ($subject_request <= 98) {
      $type = 'metadataReads';
      $operation_ordinal = ($subject_request - 95) * 10 + $subject;
    } else {
      $type = 'singleValueWrites';
      $operation_ordinal = $subject;
    }
    $super_totals{$type}++;
    $subject_totals{$subject}{$type}++;
    $operation_ordinals{$type}{$operation_ordinal}++;
    $subject_mismatch++ if $operation_ordinal % 10 != $subject;
  }
  is($super_totals{canonicalNamespaceReads}, 950, 'superblock has 950 canonical namespace reads');
  is($super_totals{metadataReads}, 40, 'superblock has 40 metadata reads');
  is($super_totals{singleValueWrites}, 10, 'superblock has ten writes, one per subject');
  for my $subject (0 .. 9) {
    is($subject_totals{$subject}{canonicalNamespaceReads}, 95, "subject $subject has 95 reads");
    is($subject_totals{$subject}{metadataReads}, 4, "subject $subject has 4 metadata reads");
    is($subject_totals{$subject}{singleValueWrites}, 1, "subject $subject has one write");
  }
  is(scalar(keys %{$operation_ordinals{canonicalNamespaceReads}}), 950, 'read ordinals are unique within superblock');
  is(scalar(keys %{$operation_ordinals{metadataReads}}), 40, 'metadata ordinals are unique within superblock');
  is(scalar(keys %{$operation_ordinals{singleValueWrites}}), 10, 'write ordinals are unique within superblock');
  is($subject_mismatch, 0, 'operation ordinal residue matches subject assignment');
  my $blocks = $load->{durationSeconds} * $load->{requestsPerOneSecondInterval} / $super->{requestCount};
  is($blocks, 3600, 'full run contains 3600 superblocks');
  is($load->{offeredTotals}{superblockCount}, $blocks, 'published superblock count');
  is($load->{offeredTotals}{totalRequests}, $blocks * 1000, 'published total request arithmetic');
  is($load->{offeredTotals}{totalRequests}, 3600000, 'full run has 3.6 million requests');
  for my $case (
    ['canonicalNamespaceReads', 950, 95, 3420000, 342000],
    ['metadataReads', 40, 4, 144000, 14400],
    ['singleValueWrites', 10, 1, 36000, 3600],
  ) {
    my ($type, $per_block, $per_subject_block, $total, $per_subject) = @$case;
    is($load->{offeredTotals}{$type}{total}, $blocks * $per_block, "$type full-run total arithmetic");
    is($load->{offeredTotals}{$type}{total}, $total, "$type exact full-run total");
    is($load->{offeredTotals}{$type}{perSubject}, $blocks * $per_subject_block, "$type per-subject arithmetic");
    is($load->{offeredTotals}{$type}{perSubject}, $per_subject, "$type exact per-subject total");
  }
  is(3599 * 950 + 94 * 10 + 9, 3419999, 'last canonical read ordinal is contiguous');
  is(3599 * 40 + 3 * 10 + 9, 143999, 'last metadata ordinal is contiguous');
  is(3599 * 10 + 9, 35999, 'last write ordinal is contiguous');
  is($load->{offeredTotals}{totalRequestsPerSubject}, 360000, 'each subject has 360000 total requests');
  is_deeply($load->{offeredTotals}{ordinalRanges}{canonicalNamespaceReadOrdinal}, [0, 3419999],
    'normative canonical read ordinal range');
  is_deeply($load->{offeredTotals}{ordinalRanges}{metadataReadOrdinal}, [0, 143999],
    'normative metadata ordinal range');
  is_deeply($load->{offeredTotals}{ordinalRanges}{writeOrdinal}, [0, 35999],
    'normative write ordinal range');
  my $first_1000 = '';
  for my $subject_request (0 .. 99) {
    my $operation = $subject_request <= 94 ? 'canonicalNamespaceRead'
      : $subject_request <= 98 ? 'metadataRead' : 'singleValueWrite';
    for my $subject (0 .. 9) {
      my $global = $subject_request * 10 + $subject;
      $first_1000 .= "$global,$subject,$operation\n";
    }
  }
  is(length($first_1000), $super->{normativeFirst1000}{byteCount},
    'normative first-1000 serialization byte count');
  is(scalar(() = $first_1000 =~ /\n/g), $super->{normativeFirst1000}{lineCount},
    'normative first-1000 serialization line count');
  is(sha256($first_1000), $super->{normativeFirst1000}{sha256},
    'normative first-1000 operation-order digest');
  is($super->{normativeFirst1000}{sha256}, $revision_fixture->{normativeFirst1000}{sha256},
    'profile and revision fixture pin the same operation-order digest');
  like($first_1000, qr/^0,0,canonicalNamespaceRead\n1,1,canonicalNamespaceRead\n/,
    'first operations are explicit and deterministic');
  like($first_1000, qr/999,9,singleValueWrite\n\z/,
    'last first-superblock operation is explicit');
  my ($write_rule_errors, %per_subject_write_ordinals) = (0);
  for my $write_ordinal (0 .. 35999) {
    my $superblock_ordinal = int($write_ordinal / 10);
    my $subject = $write_ordinal % 10;
    my $global = $superblock_ordinal * 1000 + 990 + $subject;
    my $derived = int($global / 1000) * 10 + ($global % 10);
    $write_rule_errors++ if $derived != $write_ordinal || $global % 10 != $subject ||
      int(($global % 1000) / 10) != 99;
    $per_subject_write_ordinals{$subject}{int($write_ordinal / 10)}++;
  }
  is($write_rule_errors, 0, 'global write-ordinal rule holds for all 36000 writes');
  for my $subject (0 .. 9) {
    is(scalar(keys %{$per_subject_write_ordinals{$subject}}), 3600,
      "subject $subject has 3600 distinct write ordinals");
  }
  ok(grep({ $_ eq 'subjectAttemptCounts' } @{$load->{writeCoveragePublication}{executionReportFields}}) &&
    grep({ $_ eq 'canonicalNamespaceReadOrdinalCoverage' } @{$load->{writeCoveragePublication}{executionReportFields}}),
    'actual subject and operation-ordinal coverage is separate runner evidence');

  my $write = $load->{writeTargetAssignment};
  is($write->{offeredWriteCount}, $load->{durationSeconds} * $load->{requestsPerOneSecondInterval} * $load->{singleValueWritePercent} / 100,
    'sustained reference offers 36000 writes, not full dataset coverage');
  is($write->{offeredWriteCount}, 36000, 'offered write arithmetic is exactly 36000');
  is($write->{coordinateCount}, $shape->{valuesTotal}, 'write mapping domain spans every dataset coordinate');
  is($write->{nonLocaleCoordinateCount},
    $shape->{applications} * $shape->{environmentsPerApplication} * $shape->{namespacesPerApplication} * $shape->{keysPerNamespacePerEnvironment},
    'non-locale mapping domain arithmetic');
  my $gcd = sub {
    my ($a, $b) = @_;
    ($a, $b) = ($b, $a % $b) while $b;
    return $a;
  };
  is($gcd->(7919, $write->{nonLocaleCoordinateCount}), 1, 'write mapping step is coprime with non-locale domain');
  my (%targets, %locale_counts, %write_subject_counts);
  for my $ordinal (0 .. $write->{offeredWriteCount} - 1) {
    my $locale_index = $ordinal % 20;
    my $nonlocale = (int($ordinal / 20) * 7919) % $write->{nonLocaleCoordinateCount};
    my $application = $nonlocale % $shape->{applications};
    $nonlocale = int($nonlocale / $shape->{applications});
    my $environment = $nonlocale % $shape->{environmentsPerApplication};
    $nonlocale = int($nonlocale / $shape->{environmentsPerApplication});
    my $namespace = $nonlocale % $shape->{namespacesPerApplication};
    $nonlocale = int($nonlocale / $shape->{namespacesPerApplication});
    my $key = $nonlocale % $shape->{keysPerNamespacePerEnvironment};
    my $target = join('/',
      $application, $environment, $namespace, $key, $profile->{localesInOrder}[$locale_index]);
    $targets{$target}++;
    $locale_counts{$profile->{localesInOrder}[$locale_index]}++;
    $write_subject_counts{$ordinal % 10}++;
  }
  is(scalar(keys %targets), $write->{offeredWriteCount}, 'offered write mapping has no repeated target');
  for my $subject (0 .. 9) {
    is($write_subject_counts{$subject}, 3600, "subject $subject has 3600 offered writes");
  }
  is(scalar(keys %locale_counts), 20, 'offered write sequence represents every locale');
  for my $locale (@{$profile->{localesInOrder}}) {
    is($locale_counts{$locale}, 1800, "offered write locale coverage $locale");
  }
  is($load->{writeCoveragePublication}{offeredArithmetic}{uniqueTargetCount}, scalar(keys %targets),
    'published offered unique-target arithmetic matches model');
  ok($load->{writeCoveragePublication}{executionReportRequired} &&
    $load->{writeCoveragePublication}{executionReportStatus} eq 'separate-runner-evidence-not-embedded-here',
    'actual execution coordinate/locale coverage requires separate runner evidence');
  is($profile->{percentile}{tenRunP95SortedRank}, 10, 'ten-run p95 uses tenth sorted run');
  is($profile->{databaseCompaction}{maximumRatio}, 1.25, 'database compaction ratio target');
};

contract_subtest 'ADR-0018 CSRF, JWKS, and logout replay models' => sub {
  my $dir = "$FIXTURES/identity";
  for my $file (qw(csrf-token-valid-v1.json csrf-cases-v1.json jwks-validation-cases-v1.json logout-replay-record-v1.json logout-replay-cases-v1.json)) {
    ok(-s "$dir/$file", "required identity fixture $file exists and is nonempty");
  }

  my $csrf_token = slurp_json("$dir/csrf-token-valid-v1.json");
  is_deeply(schema_errors($csrf_token, "$SCHEMAS/csrf-token-v1.schema.json"), [], 'csrf-token-v1 schema');
  my $csrf_cases = slurp_json("$dir/csrf-cases-v1.json");
  is(sha256($csrf_token->{token}), $csrf_cases->{tokenHash}, 'CSRF storage binds the token hash, not raw token');
  for my $case (@{$csrf_cases->{cases}}) {
    my $actual;
    my $now = $csrf_cases->{issuedAtMs} + $case->{nowOffsetMs};
    if (!$case->{headerPresent}) {
      $actual = {status => 403, code => 'permission_denied'};
    } elsif ($now >= timestamp_ms($csrf_token->{expiresAt})) {
      $actual = {status => 401, code => 'token_expired'};
    } elsif (sha256($case->{sessionId}) ne $csrf_cases->{sessionIdHash}) {
      $actual = {status => 403, code => 'permission_denied'};
    } else {
      $actual = {status => 200, kind => $csrf_token->{kind}};
    }
    check_expected($actual, $case->{expected}, $case->{name});
  }

  my $jwt = slurp_json("$dir/jwks-validation-cases-v1.json");
  ok($jwt->{syntheticVectorsOnly}, 'JWKS vectors are explicitly synthetic, not cryptographic evidence');
  is_deeply(schema_errors($jwt->{jwks}, "$SCHEMAS/jwks-v1.schema.json"), [], 'jwks-v1 public-key schema');
  for my $key (@{$jwt->{jwks}{keys}}) {
    is(length($key->{n}), 512, "3072-bit modulus shape for $key->{kid}");
    ok($key->{alg} eq 'RS256' && $key->{kty} eq 'RSA' && $key->{e} eq 'AQAB',
      "public signing-key shape for $key->{kid}");
  }
  for my $case (@{$jwt->{cases}}) {
    my $header = deep_merge($jwt->{baseHeader}, $case->{header} || {});
    my $claims = deep_merge($jwt->{baseClaims}, $case->{claims} || {});
    for my $name (@{$case->{omitClaims} || []}) { delete $claims->{$name}; }
    my $now = $jwt->{baseTimeMs} + $case->{nowOffsetMs};
    my $actual = {valid => JSON::PP::true};
    if ($header->{alg} ne 'RS256') {
      $actual = {valid => JSON::PP::false, code => 'invalid_algorithm'};
    } else {
      my ($key) = grep { $_->{kid} eq $header->{kid} } @{$jwt->{jwks}{keys}};
      if (!$key) {
        $actual = {valid => JSON::PP::false, code => 'unknown_kid'};
      } else {
        my @missing = grep { !exists($claims->{$_}) } qw(iss aud sub sid iat nbf exp jti);
        if (@missing || $claims->{jti} !~ /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/ ||
          $header->{kid} !~ /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/) {
          $actual = {valid => JSON::PP::false, code => 'invalid_claims'};
        } elsif ($claims->{iss} ne $jwt->{issuer}) {
          $actual = {valid => JSON::PP::false, code => 'invalid_issuer'};
        } elsif ($claims->{aud} ne $jwt->{audience}) {
          $actual = {valid => JSON::PP::false, code => 'invalid_audience'};
        } elsif ($claims->{exp} * 1000 <= $now) {
          $actual = {valid => JSON::PP::false, code => 'token_expired'};
        } elsif ($claims->{nbf} * 1000 > $now) {
          $actual = {valid => JSON::PP::false, code => 'token_not_yet_valid'};
        } elsif ($header->{kid} eq '01KDVDNA000000000000000001' &&
          $now >= $jwt->{baseTimeMs} + $jwt->{rotationOverlapMs}) {
          $actual = {valid => JSON::PP::false, code => 'key_expired'};
        }
      }
    }
    check_expected($actual, $case->{expected}, $case->{name});
  }

  my $record_file = "$dir/logout-replay-record-v1.json";
  my $record = slurp_json($record_file);
  is_deeply(schema_errors($record, "$SCHEMAS/logout-replay-record-v1.schema.json"), [], 'logout replay record schema');
  my $logout_cases = slurp_json("$dir/logout-replay-cases-v1.json");
  is(timestamp_ms($record->{expiresAt}) - ulid_timestamp_ms($record->{idempotencyKey}),
    $logout_cases->{retentionSeconds} * 1000, 'logout proof expiry uses the associated ULID retention');
  my $record_bytes = read_bytes($record_file);
  ok(index($record_bytes, 'session-id-A') < 0 && index($record_bytes, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA') < 0,
    'stored logout record contains no raw session ID or CSRF token');
  my %required_logout_cases = map { $_ => 1 } qw(
    logout_replay_after_self_revocation_non_secret
    logout_replay_rejected_after_admin_revocation
    logout_replay_different_sid_or_payload_409
    logout_replay_expired_410
    logout_replay_does_not_resurrect_session
  );
  for my $case (@{$logout_cases->{cases}}) {
    delete $required_logout_cases{$case->{name}};
    my $proof = deep_merge($logout_cases->{proof}, $case);
    my $actual = {
      replayed => JSON::PP::false,
      sessionResurrected => JSON::PP::false,
      secretReturned => JSON::PP::false,
      newCsrfTokenIssued => JSON::PP::false,
      otherEndpointAuthorized => JSON::PP::false,
    };
    my $now = ulid_timestamp_ms($proof->{idempotencyKey}) + $case->{nowOffsetMs};
    my $reason = exists($case->{revocationReason}) ? $case->{revocationReason} : $record->{revocationReason};
    if ($now >= timestamp_ms($record->{expiresAt})) {
      @{$actual}{qw(decision status code)} = ('error', 410, 'idempotency_key_expired');
    } elsif ($reason ne 'self_logout') {
      @{$actual}{qw(decision status code)} = ('error', 403, 'permission_denied');
    } elsif ($proof->{idempotencyKey} ne $record->{idempotencyKey} ||
      $proof->{payloadHash} ne $record->{payloadHash}) {
      @{$actual}{qw(decision status code)} = ('error', 409, 'idempotency_payload_mismatch');
    } elsif (sha256($proof->{sessionId}) ne $record->{sessionIdHash} ||
      sha256($proof->{csrfToken}) ne $record->{csrfTokenHash}) {
      @{$actual}{qw(decision status code)} = ('error', 409, 'resource_conflict');
    } else {
      @{$actual}{qw(decision status)} = ('replay', $record->{originalStatus});
      $actual->{replayed} = JSON::PP::true;
      $actual->{summary} = {
        resourceType => 'session',
        resourceId => $record->{sessionKeyId},
        state => 'revoked',
        secretRedacted => JSON::PP::true,
      };
      my $replay_document = {
        schemaVersion => 1,
        kind => 'idempotent-replay',
        operation => 'localLogout',
        originalStatus => $record->{originalStatus},
        summary => $actual->{summary},
        record => {
          idempotencyKey => $record->{idempotencyKey},
          payloadHash => $record->{payloadHash},
          completedAt => $record->{completedAt},
          expiresAt => $record->{expiresAt},
        },
        resultExpired => JSON::PP::false,
      };
      is_deeply(schema_errors($replay_document, "$SCHEMAS/idempotent-replay-v1.schema.json"), [],
        "$case->{name}: closed non-secret replay schema");
      my $replay_bytes = cjson($replay_document);
      ok(index($replay_bytes, $proof->{sessionId}) < 0 && index($replay_bytes, $proof->{csrfToken}) < 0,
        "$case->{name}: replay contains no raw session or CSRF secret");
    }
    check_expected($actual, $case->{expected}, $case->{name});
  }
  is_deeply([sort keys %required_logout_cases], [], 'every ADR-0018 required logout golden is present');
  diag('IDENTITY CONTRACT-MODEL ONLY: synthetic JWKS/claim decisions and hash-proof models are not cryptographic, running-server, or Phase activation evidence.');
};

contract_subtest 'OpenAPI structural contract lint' => sub {
  my $api = slurp_json($OPENAPI);
  is($api->{openapi}, '3.1.0', 'OpenAPI version');
  is($api->{'x-implementation-status'}, 'contract-only', 'OpenAPI does not claim implementation');
  ok(exists($api->{info}{contact}), 'OpenAPI info contact is present');
  like($api->{info}{description}, qr/contract.only|does not imply|not imply/i, 'OpenAPI description is contract-only');
  my ($operations, %operation_ids);
  for my $path (keys %{$api->{paths}}) {
    like($path, qr{^/v1(?:/|$)}, "path $path is under /v1");
    my $item = $api->{paths}{$path};
    for my $method (qw(get post put patch delete)) {
      next unless $item->{$method};
      my $operation = $item->{$method};
      push @$operations, { path => $path, method => $method, operation => $operation, item => $item };
      my $id = $operation->{operationId};
      like($id, qr/^[a-z][A-Za-z0-9]*$/, "operationId $id is lowerCamelCase");
      ok(!$operation_ids{$id}++, "operationId $id is unique");
      ok(ref($operation->{tags}) eq 'ARRAY' && @{$operation->{tags}}, "$id has a generated-client tag");
      ok(ref($operation->{responses}) eq 'HASH' && keys(%{$operation->{responses}}), "$id has responses");
    }
  }

  my $adr = read_bytes("$ROOT/docs/adr/0010-openapi-paths-and-error-codes.md");
  my ($registry) = $adr =~ /### Skeleton operation registry(.*?)### Error envelope/s;
  my @expected_ids;
  for my $line (split /\n/, $registry) {
    next unless $line =~ /^\|/;
    my @cells = split /\|/, $line;
    next unless @cells > 3;
    push @expected_ids, $cells[2] =~ /`([a-z][A-Za-z0-9]*)`/g;
  }
  my @actual_registry_ids = sort keys %operation_ids;
  my @expected_registry_ids = sort @expected_ids;
  is_deeply(\@actual_registry_ids, \@expected_registry_ids,
    'OpenAPI operationIds exactly match the active ADR-0010 registry (hard failure on any delta)');
  if (!deep_eq(\@actual_registry_ids, \@expected_registry_ids)) {
    my %actual = map { $_ => 1 } @actual_registry_ids;
    my %expected = map { $_ => 1 } @expected_registry_ids;
    diag('Active registry operations missing in OpenAPI: ' . join(', ', grep { !$actual{$_} } @expected_registry_ids));
    diag('Active OpenAPI operations absent from registry: ' . join(', ', grep { !$expected{$_} } @actual_registry_ids));
  }
  ok(!exists($operation_ids{prepareDeletion}) && !exists($operation_ids{applyDeletion}),
    'held generic replacement deletion routes remain absent');
  is($api->{'x-active-authority'}{controllingHandoff}, 'ADR-0019', 'ADR-0019 is the controlling handoff');
  is_deeply($api->{'x-active-authority'}{nonNormativeBackground}, ['ADR-0017'],
    'ADR-0017 is labeled non-normative background only');
  is($api->{'x-active-authority'}{exactByteEtagAlgorithm}, 'v1', 'exact-byte ETag v1 is active');
  is_deeply($api->{'x-active-authority'}{heldOperationIds}, ['prepareDeletion', 'applyDeletion'],
    'only generic replacement deletion operations are held');
  # P2-009/ADR-0036 ratified the implemented P2-007 translation deletes
  # (deleteTranslationKey/deleteTranslationValue) from the contract-only
  # placeholder deleteTranslation; ratified by coordinator decision in the P2-009 round-1 review.
  my @existing_deletes = qw(deleteApplication removeLanguage deleteNamespace deleteEnvironment deleteTranslationKey deleteTranslationValue);
  is_deeply($api->{'x-active-authority'}{preservedExistingDeleteOperationIds}, \@existing_deletes,
    'every existing resource-delete operation is preserved');
  for my $id (@existing_deletes) {
    my ($entry) = grep { $_->{operation}{operationId} eq $id } @$operations;
    ok($entry, "existing resource delete $id remains in OpenAPI");
    if ($entry) {
      my $expected_status = $id =~ /^deleteTranslation(?:Key|Value)$/
        ? 'active-existing-P2-007-contract-preserved'
        : 'active-existing-resource-delete-preserved';
      is($entry->{operation}{'x-adr-status'}, $expected_status, "$id is active, not a held replacement");
    }
  }

  my $walk_refs;
  $walk_refs = sub {
    my ($value) = @_;
    if (ref($value) eq 'HASH') {
      if (exists $value->{'$ref'}) {
        my $ref = $value->{'$ref'};
        if ($ref !~ m{^https?://}) {
          my @resolved = eval { resolve_reference($ref, $OPENAPI) };
          ok(@resolved == 3, "reference $ref resolves") or diag($@);
        }
      }
      $walk_refs->($_) for values %$value;
    } elsif (ref($value) eq 'ARRAY') {
      $walk_refs->($_) for @$value;
    }
  };
  $walk_refs->($api);

  for my $entry (@$operations) {
    my ($path, $method, $operation, $item) = @{$entry}{qw(path method operation item)};
    my $id = $operation->{operationId};
    my @parameters = (@{$item->{parameters} || []}, @{$operation->{parameters} || []});
    my @resolved_parameters;
    for my $parameter (@parameters) {
      if (exists $parameter->{'$ref'}) {
        my ($resolved) = resolve_reference($parameter->{'$ref'}, $OPENAPI);
        push @resolved_parameters, $resolved;
      } else {
        push @resolved_parameters, $parameter;
      }
    }
    while ($path =~ /\{([^}]+)\}/g) {
      my $variable = $1;
      my ($parameter) = grep { $_->{name} eq $variable && $_->{in} eq 'path' && $_->{required} } @resolved_parameters;
      ok($parameter, "$id path parameter $variable is required");
    }
    next unless $method =~ /^(?:post|put|patch|delete)$/;
    next if $path =~ m{/auth/login$|/auth/oidc/|/bootstrap};
    my ($idempotency) = grep { $_->{name} eq 'Idempotency-Key' && $_->{in} eq 'header' && $_->{required} } @resolved_parameters;
    ok($idempotency, "$id requires Idempotency-Key");
    ok(exists($operation->{responses}{409}), "$id documents payload-mismatch 409");
    ok(exists($operation->{responses}{410}), "$id documents expired-key 410");
  }

  for my $entry (grep { $_->{path} =~ m{/export$} } @$operations) {
    my $response = $entry->{operation}{responses}{200};
    if (exists $response->{'$ref'}) {
      ($response) = resolve_reference($response->{'$ref'}, $OPENAPI);
    }
    my $headers = $response->{headers} || {};
    my $operation_id = $entry->{operation}{operationId};
    for my $header (qw(Content-Revision Structure-Revision Export-Structure-Hash ETag)) {
      ok(exists($headers->{$header}), "$operation_id documents $header");
    }
  }
  for my $operation_id (qw(applyExactReplace applyPreviousCopy)) {
    my ($apply) = grep { $_->{operation}{operationId} eq $operation_id } @$operations;
    ok($apply, "$operation_id operation exists");
    next unless $apply;
    my @parameters = (@{$apply->{item}{parameters} || []}, @{$apply->{operation}{parameters} || []});
    my @resolved;
    for my $parameter (@parameters) {
      my ($resolved_parameter) = exists($parameter->{'$ref'})
        ? resolve_reference($parameter->{'$ref'}, $OPENAPI) : ($parameter);
      push @resolved, $resolved_parameter;
    }
    my ($receipt) = grep { $_->{name} eq 'X-I18N-Receipt' && $_->{in} eq 'header' && $_->{required} } @resolved;
    ok($receipt, "$operation_id requires X-I18N-Receipt header parameter");
    ok(!grep({ $_->{name} eq 'If-Match' } @resolved),
      "$operation_id removes redundant unbound If-Match precondition");
    if ($operation_id eq 'applyExactReplace') {
      my $content = $apply->{operation}{requestBody}{content};
      my $json_schema = $content->{'application/vnd.i18n.canonical+json; schema=1'}{schema};
      is($json_schema->{'$ref'}, '../../../docs/contract/schemas/desired-state-v1.schema.json',
        'exact apply uses the direct desired-state schema, not a wrapper');
      my $ndjson_schema = $content->{'application/vnd.i18n.canonical+ndjson; schema=1'}{schema};
      ok(exists($ndjson_schema->{oneOf}), 'exact apply publishes NDJSON header/record schemas');
    }
  }
  my ($preview) = grep { $_->{operation}{operationId} eq 'previewExactReplace' } @$operations;
  my $preview_schema = $preview->{operation}{requestBody}{content}{'application/vnd.i18n.canonical+json; schema=1'}{schema};
  is($preview_schema->{'$ref'}, '../../../docs/contract/schemas/desired-state-v1.schema.json',
    'exact preview uses the direct desired-state schema');
  ok(!exists($api->{components}{schemas}{ExactReplaceApplyRequest}) &&
    !exists($api->{components}{schemas}{ExactReplacePreviewRequest}), 'obsolete exact-replace wrappers are removed');
  my %recordable_response = (
    400 => 'BadRequest', 404 => 'NotFound', 409 => 'Conflict', 412 => 'PreconditionFailed',
    500 => 'InternalError', 503 => 'ServiceUnavailable', 504 => 'DeadlineExceeded',
  );
  is_deeply([sort { $a <=> $b } @{$api->{'x-api008-replay-contract'}{recordableStatuses}}],
    [sort { $a <=> $b } keys %recordable_response], 'recordable replay status registry is explicit');
  for my $status (sort { $a <=> $b } keys %recordable_response) {
    my $response = $api->{components}{responses}{$recordable_response{$status}};
    ok(exists($response->{content}{'application/vnd.i18n.error+json; schema=1'}) &&
      exists($response->{content}{'application/vnd.i18n.canonical+json; schema=1'}),
      "$status has distinct first-error and recorded-replay body alternatives");
    for my $header (qw(Idempotency-Replayed Idempotency-Payload-Hash Idempotency-Expires-At)) {
      ok(exists($response->{headers}{$header}), "$status documents $header for recorded outcomes");
    }
  }
  for my $name (qw(Gone IdempotencyKeyExpired JobResultExpired)) {
    my $response = $api->{components}{responses}{$name};
    ok(!exists($response->{content}{'application/vnd.i18n.canonical+json; schema=1'}),
      "$name fresh expiry remains structured-error-only");
    ok(!exists($response->{headers}{'Idempotency-Replayed'}),
      "$name fresh expiry has no replay header");
  }
  ok(grep({ $_ eq 'idempotency_payload_mismatch' } @{$api->{'x-api008-replay-contract'}{freshStructuredErrorOnlyCodes}}),
    'fresh payload mismatch is explicitly excluded from replay');

  my @ordinary_json_mutations = grep {
    $_->{method} =~ /^(?:post|put|patch|delete)$/ &&
    $_->{path} !~ m{/auth/login$|/auth/oidc/|/bootstrap} &&
    exists($_->{operation}{requestBody}{content}{'application/json'})
  } @$operations;
  is(scalar(@ordinary_json_mutations), 19, 'all 19 ordinary-JSON mutations use the published hash profile');
  ok(exists($api->{'x-api008-ordinary-json'}{contentSchemaBase}) &&
    $api->{'x-api008-ordinary-json'}{canonicalization} eq 'strict-parse-schema-validate-then-cjson-v1',
    'ordinary JSON parsed-body canonicalization and content-schema base are normative');
  for my $entry (@ordinary_json_mutations) {
    my $schema = $entry->{operation}{requestBody}{content}{'application/json'}{schema};
    like($schema->{'$ref'}, qr{^#/components/schemas/[A-Za-z][A-Za-z0-9]*$},
      "$entry->{operation}{operationId} has a stable content-schema identity");
  }
  my $copy_schema = slurp_json("$SCHEMAS/copy-apply-v1.schema.json");
  for my $field (qw(schemaVersion kind)) {
    ok(grep({ $_ eq $field } @{$copy_schema->{required}}), "copy apply requires $field");
    ok(exists($copy_schema->{properties}{$field}), "copy apply defines $field");
  }
  is($copy_schema->{properties}{schemaVersion}{const}, 1, 'copy apply schemaVersion is closed to v1');
  is($copy_schema->{properties}{kind}{const}, 'copy-apply', 'copy apply kind is closed');
  ok(!grep({ /incarnation/i } @{$copy_schema->{required}}),
    'held incarnation/ABA bindings are not exposed by copy apply');
  my $hash_envelope_schema = slurp_json("$SCHEMAS/idempotency-request-v1.schema.json");
  ok(!exists($hash_envelope_schema->{properties}{confirmation}) &&
    !exists($hash_envelope_schema->{properties}{target}{properties}{incarnations}),
    'held deletion-confirmation and incarnation bindings are absent from the active hash envelope');

  my ($logout) = grep { $_->{operation}{operationId} eq 'localLogout' } @$operations;
  is($logout->{operation}{'x-deferred-until'}, 'P2-001', 'public logout is explicitly deferred');
  ok(!exists($logout->{operation}{'x-adr-blocked'}), 'stale logout ADR blocker is removed');
  is($logout->{operation}{'x-logout-replay'}{eligibleRevocationReason}, 'self_logout',
    'only self_logout is eligible for narrow post-revocation replay');
  is($logout->{operation}{'x-logout-replay'}{ineligibleReasonStatus}, 403, 'ineligible revocation reason returns 403');
  is($logout->{operation}{'x-logout-replay'}{sidPayloadOrCsrfMismatchStatus}, 409, 'sid/payload/CSRF mismatch returns 409');
  is($logout->{operation}{'x-logout-replay'}{expiredUlidStatus}, 410, 'expired logout ULID returns 410');
  ok(!$logout->{operation}{'x-logout-replay'}{sessionResurrection} &&
    !$logout->{operation}{'x-logout-replay'}{secretReturned} &&
    !$logout->{operation}{'x-logout-replay'}{newCsrfTokenIssued} &&
    !$logout->{operation}{'x-logout-replay'}{otherEndpointAuthorized},
    'logout replay cannot resurrect a session, issue secrets, or authorize other endpoints');
  my @logout_parameters = map {
    my ($resolved) = resolve_reference($_->{'$ref'}, $OPENAPI);
    $resolved;
  } @{$logout->{operation}{parameters}};
  ok(grep({ $_->{name} eq 'Idempotency-Key' && $_->{required} } @logout_parameters),
    'logout requires instance idempotency key');
  ok(grep({ $_->{name} eq 'X-I18N-CSRF' && $_->{required} } @logout_parameters),
    'logout requires original CSRF token for cookie authentication');
  ok(!grep({ $_->{name} eq 'If-Match' } @logout_parameters),
    'logout has no redundant If-Match parameter');
  is($api->{components}{securitySchemes}{csrfToken}{name}, 'X-I18N-CSRF',
    'ADR-0018 CSRF header spelling');
  my ($if_none_match) = resolve_reference('#/components/parameters/IfNoneMatch', $OPENAPI);
  is($if_none_match->{name}, 'If-None-Match', 'conditional request header spelling');
};

contract_subtest 'ADR and public contract artifacts' => sub {
  for my $number ('0001' .. '0019') {
    my @files = glob("$ROOT/docs/adr/$number-*.md");
    is(scalar(@files), 1, "ADR $number exists exactly once");
    ok(-s $files[0], "ADR $number is nonempty") if @files;
  }
  my $stack = read_bytes("$ROOT/docs/adr/0004-default-stack-and-versions.md");
  like($stack, qr/Core pins root-confirmed/, 'stack ADR distinguishes root-confirmed pins');
  like($stack, qr/adoption is pending|adoption pending/, 'stack ADR does not claim selected packages are adopted');
  if (-f "$ROOT/go.mod") {
    my $go_mod = read_bytes("$ROOT/go.mod");
    like($go_mod, qr/module github\.com\/sempeters\/i18n/, 'root module matches ADR');
    like($go_mod, qr/go 1\.27\.5/, 'root Go version matches ADR');
    like($go_mod, qr/github\.com\/jackc\/pgx\/v5 v5\.13\.0/, 'root pgx version matches ADR');
    like($go_mod, qr/github\.com\/spf13\/cobra v1\.10\.2/, 'root Cobra version matches ADR');
    like($go_mod, qr/modernc\.org\/sqlite v1\.64\.0/, 'root SQLite version matches ADR');
  }
  if (-f "$ROOT/web/package.json") {
    my $package = slurp_json("$ROOT/web/package.json");
    is($package->{engines}{node}, '24.24.0', 'root Node version matches ADR');
    is($package->{engines}{npm}, '11.21.3', 'root npm version matches ADR');
    is($package->{dependencies}{react}, '19.3.1', 'root React version matches ADR');
    is($package->{dependencies}{'react-dom'}, '19.3.1', 'root React DOM version matches ADR');
    is($package->{devDependencies}{vite}, '8.4.5', 'root Vite version matches ADR');
    is($package->{devDependencies}{'@vitejs/plugin-react'}, '6.3.1', 'root React plugin version matches ADR');
    is($package->{devDependencies}{typescript}, '7.1.2', 'root TypeScript version matches ADR');
    is($package->{devDependencies}{vitest}, '5.1.2', 'root Vitest version matches ADR');
  }
  ok(-s "$CONTRACT/defaults-v1.json", 'machine-readable defaults exist');
  ok(-s "$CONTRACT/language-catalog-v1.json", 'machine-readable language catalog exists');
  ok(-s "$CONTRACT/benchmark-profile-v1.json", 'machine-readable benchmark profile exists');
};

done_testing();
