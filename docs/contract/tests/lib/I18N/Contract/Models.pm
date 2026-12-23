package I18N::Contract::Models;

use strict;
use warnings;
use Exporter qw(import);
use JSON::PP ();
use I18N::Contract::Util qw(cjson sha256 sha256_hex ulid_timestamp_ms deep_merge);

our @EXPORT_OK = qw(
  config_retention_error retention_decision record_decision sequential_replay_decision
  revision_compute weak_etag_match
);

sub _error {
  my ($status, $code, %counts) = @_;
  return {
    decision => 'http_error', httpStatus => $status, code => $code,
    executionStarts => 0, writes => 0, providerCalls => 0, %counts,
  };
}

sub config_retention_error {
  my ($retention, $idempotency, $job) = @_;
  return 'retention_minimum' if $idempotency < $retention->{idempotencyMinSeconds};
  return 'retention_minimum' if $job < $retention->{jobResultMinSeconds};
  return 'retention_order' if $idempotency < $job;
  return undef;
}

sub retention_decision {
  my ($case, $ulid_ms, $defaults) = @_;
  my $now = $ulid_ms + $case->{nowOffsetMs};
  my $i = $ulid_ms + $case->{idempotencySeconds} * 1000;
  my $j = $ulid_ms + $case->{jobCreatedOffsetMs} + $case->{jobResultSeconds} * 1000;
  my $r = $ulid_ms + $case->{receiptIssuedOffsetMs} + $defaults->{retention}{receiptValiditySeconds} * 1000;
  my $diagnostics = { nowMs => $now, idempotencyExpiryMs => $i, jobResultExpiryMs => $j, receiptExpiryMs => $r };
  my $skew_ms = $defaults->{idempotency}{ulidFutureSkewSeconds} * 1000;
  return (_error(400, 'idempotency_clock_skew'), $diagnostics) if $now < $ulid_ms - $skew_ms;
  return (_error(410, 'idempotency_key_expired'), $diagnostics) if $now >= $i;

  if ($case->{recordState} eq 'completed') {
    return (_error(409, 'idempotency_payload_mismatch'), $diagnostics) if $case->{payloadMismatch};
    my $job = $case->{operation} eq 'startTranslationJob';
    my $expired = $job && $now >= $j ? JSON::PP::true : JSON::PP::false;
    return ({
      decision => 'replay', httpStatus => $job ? 202 : 200,
      resultExpired => $expired, executionStarts => 0, writes => 0, providerCalls => 0,
    }, $diagnostics);
  }

  my $result = { executionStarts => 1, writes => 0, providerCalls => 0 };
  if ($case->{operation} eq 'applyExactReplace' && $now >= $r) {
    return ({ %{_error(409, 'receipt_expired')}, %$result }, $diagnostics);
  }
  if (!$case->{currentRevisionMatches}) {
    return ({ %{_error(409, 'revision_conflict')}, %$result }, $diagnostics);
  }
  my $job = $case->{operation} eq 'startTranslationJob';
  return ({
    decision => 'execute', httpStatus => $job ? 202 : 200,
    executionStarts => 1, writes => 1, providerCalls => $job ? 1 : 0,
  }, $diagnostics);
}

sub _tuple {
  my ($request) = @_;
  return join "\0", @{$request}{qw(subject operation applicationScope idempotencyKey)};
}

sub record_decision {
  my ($request, $records, $defaults) = @_;
  my $ulid_ms = ulid_timestamp_ms($request->{idempotencyKey});
  my $now = $ulid_ms + $request->{nowOffsetMs};
  my $expiry = $ulid_ms + $defaults->{retention}{idempotencySeconds} * 1000;
  my $skew = $defaults->{idempotency}{ulidFutureSkewSeconds} * 1000;
  return _error(400, 'idempotency_clock_skew') if $now < $ulid_ms - $skew;
  return _error(410, 'idempotency_key_expired') if $now >= $expiry;
  my ($record) = grep {
    $_->{subject} eq $request->{subject} &&
    $_->{operation} eq $request->{operation} &&
    $_->{applicationScope} eq $request->{applicationScope} &&
    $_->{idempotencyKey} eq $request->{idempotencyKey}
  } @$records;
  if (!$record) {
    my $job = $request->{operation} eq 'startTranslationJob';
    return {
      decision => 'execute', httpStatus => $request->{successStatus} || ($job ? 202 : 200),
      executionStarts => 1, writes => 1, providerCalls => $job ? 1 : 0,
    };
  }
  return _error(409, 'idempotency_payload_mismatch')
    if $record->{payloadHash} ne $request->{payloadHash};
  if ($record->{state} eq 'completed') {
    return {
      decision => 'replay', httpStatus => $record->{originalStatus},
      executionStarts => 0, writes => 0, providerCalls => 0,
    };
  }
  return _error(503, 'idempotency_recovery_required') if $record->{uncertain};
  return _error(503, 'idempotency_wait_timeout')
    if exists($request->{ownerCompletes}) && !$request->{ownerCompletes};
  return {
    decision => 'wait', eventualHttpStatus => $record->{originalStatus},
    executionStarts => 0, writes => 0, providerCalls => 0,
  };
}

sub sequential_replay_decision {
  my ($requests, $defaults) = @_;
  my %records;
  my (@statuses, @replayed);
  my ($execution_starts, $writes, $provider_calls) = (0, 0, 0);
  for my $request (@$requests) {
    my $ulid_ms = ulid_timestamp_ms($request->{idempotencyKey});
    my $now = $ulid_ms + $request->{nowOffsetMs};
    my $expiry = $ulid_ms + $defaults->{retention}{idempotencySeconds} * 1000;
    my $skew = $defaults->{idempotency}{ulidFutureSkewSeconds} * 1000;
    if ($now < $ulid_ms - $skew) {
      push @statuses, 400; push @replayed, JSON::PP::false; next;
    }
    if ($now >= $expiry) {
      push @statuses, 410; push @replayed, JSON::PP::false; next;
    }
    my $tuple = _tuple($request);
    if (!exists $records{$tuple}) {
      my $job = $request->{operation} eq 'startTranslationJob';
      my $status = $request->{successStatus} || ($job ? 202 : 200);
      $records{$tuple} = { payloadHash => $request->{payloadHash}, originalStatus => $status };
      $execution_starts++; $writes++; $provider_calls++ if $job;
      push @statuses, $status; push @replayed, JSON::PP::false;
      next;
    }
    if ($records{$tuple}{payloadHash} ne $request->{payloadHash}) {
      push @statuses, 409; push @replayed, JSON::PP::false;
      next;
    }
    push @statuses, $records{$tuple}{originalStatus};
    push @replayed, JSON::PP::true;
  }
  return {
    executionStarts => $execution_starts, writes => $writes, providerCalls => $provider_calls,
    httpStatuses => \@statuses, replayed => \@replayed,
  };
}

sub revision_compute {
  my ($config, $representation_bytes) = @_;
  my $export_hash = sha256(cjson($config->{exportStructureInput}));
  my $representation_hash = sha256($representation_bytes);
  my $input = {
    schemaVersion => 1,
    kind => 'export-etag',
    exportSchemaVersion => $config->{exportSchemaVersion},
    target => $config->{target},
    format => $config->{format},
    contentRevision => $config->{contentRevision},
    exportStructureHash => $export_hash,
    representationSha256 => $representation_hash,
  };
  my $identifier = 'v1-' . sha256_hex(cjson($input));
  return {
    exportStructureHash => $export_hash,
    representationSha256 => $representation_hash,
    strongEtag => '"' . $identifier . '"',
    weakEtag => 'W/"' . $identifier . '"',
    etagInput => $input,
  };
}

sub weak_etag_match {
  my ($left, $right) = @_;
  $left =~ s/^W\///;
  $right =~ s/^W\///;
  return $left eq $right;
}

1;
