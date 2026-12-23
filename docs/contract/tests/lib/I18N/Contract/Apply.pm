package I18N::Contract::Apply;

use strict;
use warnings;
use Exporter qw(import);
use File::Spec ();
use JSON::PP ();
use I18N::Contract::Util qw(
  read_bytes decode_json_bytes slurp_json cjson sha256 parse_ndjson ndjson_body_hash
);
use I18N::Contract::Schema qw(schema_errors);
use I18N::Contract::Semantics qw(
  snapshot_errors desired_errors ndjson_to_document diff_exact_replace after_errors
);

our @EXPORT_OK = qw(evaluate_apply_case load_contract_document);

sub _result {
  my (%fields) = @_;
  return {
    executionStarts => 0, writeAttempts => 0, committedWrites => 0,
    outboxEvents => 0, replayed => JSON::PP::false, %fields,
  };
}

sub load_contract_document {
  my ($path, $schema_dir, $kind) = @_;
  my $raw = read_bytes($path);
  if ($path =~ /\.ndjson\z/) {
    my $records = eval { parse_ndjson($raw) };
    return (undef, $raw, undef, ['invalid_ndjson: ' . $@], 'invalid_ndjson') if !$records;
    my $header_kind = $records->[0]{value}{kind};
    my %schemas = (
      'desired-state-ndjson-header' => 'desired-state-ndjson-header-v1.schema.json',
      'desired-state-ndjson-key' => 'desired-state-ndjson-key-v1.schema.json',
      'snapshot-ndjson-header' => 'snapshot-ndjson-header-v1.schema.json',
      'snapshot-ndjson-key' => 'snapshot-ndjson-key-v1.schema.json',
      'upsert-ndjson-header' => 'upsert-ndjson-header-v1.schema.json',
      'upsert-ndjson-item' => 'upsert-ndjson-item-v1.schema.json',
    );
    for my $record (@$records) {
      my $record_kind = $record->{value}{kind};
      return (undef, $raw, $records, ["unknown NDJSON kind $record_kind"], 'validation_failed')
        unless $schemas{$record_kind};
      my $errors = schema_errors($record->{value}, File::Spec->catfile($schema_dir, $schemas{$record_kind}));
      return (undef, $raw, $records, $errors, 'unknown_field')
        if grep { /unknown field/ } @$errors;
      return (undef, $raw, $records, $errors, 'validation_failed') if @$errors;
    }
    my $document_kind = $header_kind =~ /^desired-state-/ ? 'desired-state'
      : $header_kind =~ /^snapshot-/ ? 'snapshot' : 'upsert';
    my ($document, $errors) = ndjson_to_document($records, $document_kind);
    my ($code) = grep { /duplicate_key/ } @$errors;
    return ($document, $raw, $records, $errors, $code ? 'duplicate_key' : 'validation_failed') if @$errors;
    return ($document, $raw, $records, [], undef);
  }
  my $document = eval { decode_json_bytes($raw) };
  return (undef, $raw, undef, ['invalid_json: ' . $@], 'invalid_json') if !$document;
  my $canonical = eval { cjson($document) };
  return (undef, $raw, undef, ['invalid_canonical_json: ' . $@], 'invalid_canonical_json') if !$canonical;
  return (undef, $raw, undef, ['invalid_canonical_json: bytes differ'], 'invalid_canonical_json')
    if $canonical ne $raw;
  my $schema = $kind . '-v1.schema.json';
  my $errors = schema_errors($document, File::Spec->catfile($schema_dir, $schema));
  return (undef, $raw, undef, $errors, 'unknown_field') if grep { /unknown field/ } @$errors;
  return (undef, $raw, undef, $errors, 'validation_failed') if @$errors;
  return ($document, $raw, undef, [], undef);
}

sub evaluate_apply_case {
  my ($case, $fixture_dir, $schema_dir) = @_;
  my $current_path = File::Spec->catfile($fixture_dir, $case->{currentStateFile});
  my ($current, undef, undef, $current_errors, $current_code) =
    load_contract_document($current_path, $schema_dir, 'snapshot');
  return (_result(httpStatus => 500, code => 'internal_error', afterFile => $case->{currentStateFile}),
    { errors => $current_errors }) if $current_errors && @$current_errors;
  my $current_semantic_errors = snapshot_errors($current);
  return (_result(httpStatus => 500, code => 'internal_error', afterFile => $case->{currentStateFile}),
    { errors => $current_semantic_errors }) if @$current_semantic_errors;

  if (!$case->{targetRead} || !$case->{targetWrite}) {
    return (_result(httpStatus => 403, code => 'permission_denied', afterFile => $case->{currentStateFile}), {});
  }

  my $desired_path = File::Spec->catfile($fixture_dir, $case->{desiredStateFile});
  my ($desired, $raw, $records, $desired_errors, $desired_code) =
    load_contract_document($desired_path, $schema_dir, 'desired-state');
  return (_result(httpStatus => 400, code => $desired_code || 'validation_failed', afterFile => $case->{currentStateFile}),
    { errors => $desired_errors }) if $desired_errors && @$desired_errors;

  return (_result(httpStatus => 410, code => 'idempotency_key_expired', afterFile => $case->{currentStateFile}), {})
    if $case->{idempotencyExpired} || $case->{idempotencyState} eq 'expired';

  if ($case->{idempotencyState} eq 'completed') {
    return (_result(httpStatus => 409, code => 'idempotency_payload_mismatch', afterFile => $case->{currentStateFile}), {})
      unless $case->{idempotencyPayloadHashMatches};
    return (_result(
      httpStatus => $case->{originalStatus}, replayed => JSON::PP::true,
      afterFile => $case->{currentStateFile},
    ), { replayed_before_domain_checks => 1 });
  }

  my $result = _result(executionStarts => 1, afterFile => $case->{currentStateFile});
  my $expected_locales = $current->{locales};
  my $expected_namespaces = [map { $_->{slug} } @{$current->{namespaces}}];
  my $semantic_errors = desired_errors($desired, $expected_locales, $expected_namespaces);
  if (@$semantic_errors) {
    my $incomplete = grep { /locale_required|namespace_required/ } @$semantic_errors;
    $result->{httpStatus} = 400;
    $result->{code} = $incomplete ? 'desired_state_incomplete' : 'validation_failed';
    return ($result, { errors => $semantic_errors });
  }
  if ($case->{receiptExpired}) {
    $result->{httpStatus} = 409; $result->{code} = 'receipt_expired';
    return ($result, {});
  }
  if ($case->{currentContentRevision} ne $case->{receiptTargetContentRevision} ||
      $desired->{expectedContentRevision} ne $case->{receiptTargetContentRevision}) {
    $result->{httpStatus} = 409; $result->{code} = 'revision_conflict';
    return ($result, {});
  }
  if ($case->{currentStructureRevision} ne $case->{receiptStructureRevision} ||
      $desired->{expectedStructureRevision} ne $case->{receiptStructureRevision}) {
    $result->{httpStatus} = 409; $result->{code} = 'receipt_stale';
    return ($result, {});
  }
  if (!$case->{desiredPayloadHashMatches} || !$case->{changeSetHashMatches}) {
    $result->{httpStatus} = 409; $result->{code} = 'receipt_hash_mismatch';
    return ($result, {});
  }
  if (!$case->{stagingAvailable}) {
    $result->{httpStatus} = 409; $result->{code} = 'receipt_stale';
    return ($result, {});
  }

  my $desired_hash = $records ? ndjson_body_hash($records) : sha256(cjson($desired));
  my ($change_set, $counts) = diff_exact_replace($current, $desired, $desired_hash);
  my $change_errors = schema_errors($change_set, File::Spec->catfile($schema_dir, 'change-set-v1.schema.json'));
  return (_result(httpStatus => 500, code => 'internal_error', executionStarts => 1, afterFile => $case->{currentStateFile}),
    { errors => $change_errors }) if @$change_errors;

  if ($case->{failureInjection} eq 'write') {
    $result->{httpStatus} = 503; $result->{code} = 'database_unavailable';
    $result->{writeAttempts} = 1;
    return ($result, { desiredHash => $desired_hash, changeSet => $change_set, counts => $counts });
  }

  my $after_path = File::Spec->catfile($fixture_dir, 'after-v1.json');
  my $after = slurp_json($after_path);
  my $after_errors = after_errors($after, $desired, $current);
  return (_result(httpStatus => 500, code => 'internal_error', executionStarts => 1, afterFile => $case->{currentStateFile}),
    { errors => $after_errors }) if @$after_errors;

  $result->{httpStatus} = 200;
  $result->{writeAttempts} = 1;
  $result->{committedWrites} = 1;
  $result->{outboxEvents} = 1;
  $result->{afterFile} = 'after-v1.json';
  return ($result, { desiredHash => $desired_hash, changeSet => $change_set, counts => $counts, after => $after });
}

1;
