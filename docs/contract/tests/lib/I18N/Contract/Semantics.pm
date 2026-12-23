package I18N::Contract::Semantics;

use strict;
use warnings;
use Exporter qw(import);
use Math::BigInt ();
use I18N::Contract::Util qw(deep_eq deep_merge locale_error revision_error);

our @EXPORT_OK = qw(
  snapshot_errors upsert_errors desired_errors ndjson_to_document
  index_snapshot diff_exact_replace after_errors
);

sub _locale_set_errors {
  my ($map, $locales, $path) = @_;
  my @errors;
  return @errors unless ref($map) eq 'HASH';
  my %expected = map { $_ => 1 } @$locales;
  my %actual = map { $_ => 1 } keys %$map;
  for my $locale (@$locales) {
    push @errors, "$path: locale_required $locale" unless $actual{$locale};
  }
  for my $locale (keys %actual) {
    push @errors, "$path: locale_unknown $locale" unless $expected{$locale};
  }
  return @errors;
}

sub snapshot_errors {
  my ($document) = @_;
  my @errors;
  return ['snapshot is not an object'] unless ref($document) eq 'HASH';
  my $locales = $document->{locales};
  return ['snapshot locales are missing'] unless ref($locales) eq 'ARRAY';
  my %locale_seen;
  for my $locale (@$locales) {
    my $error = locale_error($locale);
    push @errors, "snapshot locale $locale: $error" if $error;
    push @errors, "snapshot duplicate locale $locale" if $locale_seen{$locale}++;
  }
  for my $field (qw(contentRevision structureRevision)) {
    my $error = revision_error($document->{revisionVector}{$field});
    push @errors, "snapshot $field: $error" if $error;
  }
  my $namespaces = $document->{namespaces};
  return \@errors unless ref($namespaces) eq 'ARRAY';
  my ($previous_namespace, %namespace_seen);
  for my $namespace (@$namespaces) {
    my $slug = $namespace->{slug};
    push @errors, 'snapshot namespaces are not sorted' if defined($previous_namespace) && $previous_namespace gt $slug;
    push @errors, "snapshot duplicate namespace $slug" if $namespace_seen{$slug}++;
    $previous_namespace = $slug;
    my ($previous_key, %key_seen);
    for my $key (@{$namespace->{keys} || []}) {
      my $name = $key->{key};
      push @errors, "snapshot keys are not sorted in $slug" if defined($previous_key) && $previous_key gt $name;
      push @errors, "snapshot duplicate key $slug/$name" if $key_seen{$name}++;
      $previous_key = $name;
      push @errors, _locale_set_errors($key->{values}, $locales, "$slug/$name values");
      push @errors, _locale_set_errors($key->{revisions}, $locales, "$slug/$name revisions");
      for my $locale (keys %{$key->{revisions} || {}}) {
        my $error = revision_error($key->{revisions}{$locale});
        push @errors, "snapshot revision $slug/$name/$locale: $error" if $error;
      }
    }
  }
  if (defined $document->{namespace}) {
    push @errors, 'namespace-filtered snapshot must contain exactly its requested namespace'
      unless @$namespaces == 1 && $namespaces->[0]{slug} eq $document->{namespace};
  }
  return \@errors;
}

sub upsert_errors {
  my ($document, $canonical_bytes) = @_;
  my @errors;
  return ['upsert is not an object'] unless ref($document) eq 'HASH';
  my $error = revision_error($document->{expectedStructureRevision});
  push @errors, "upsert structure revision: $error" if $error;
  push @errors, 'upsert decoded canonical JSON exceeds 32 MiB'
    if defined($canonical_bytes) && length($canonical_bytes) > 33554432;
  my $items = $document->{items};
  return \@errors unless ref($items) eq 'ARRAY';
  my ($previous, %seen, $value_count);
  for my $item (@$items) {
    my $identity = $item->{namespace} . "\0" . $item->{key};
    push @errors, 'upsert items are not sorted' if defined($previous) && $previous gt $identity;
    push @errors, "upsert duplicate item $item->{namespace}/$item->{key}" if $seen{$identity}++;
    $previous = $identity;
    my @value_locales = sort keys %{$item->{values} || {}};
    my @base_locales = sort keys %{$item->{baseRevisions} || {}};
    push @errors, "upsert values/baseRevisions locale mismatch at $item->{namespace}/$item->{key}"
      unless deep_eq(\@value_locales, \@base_locales);
    push @errors, "upsert empty values at $item->{namespace}/$item->{key}" unless @value_locales;
    $value_count += scalar(@value_locales);
    for my $locale (@base_locales) {
      my $revision_error = revision_error($item->{baseRevisions}{$locale});
      push @errors, "upsert base revision $item->{namespace}/$item->{key}/$locale: $revision_error" if $revision_error;
    }
  }
  push @errors, 'upsert exceeds 10000 values' if $value_count > 10000;
  return \@errors;
}

sub desired_errors {
  my ($document, $expected_locales, $expected_namespaces) = @_;
  my @errors;
  return ['desired state is not an object'] unless ref($document) eq 'HASH';
  my $locales = $document->{locales};
  return ['desired-state locales are missing'] unless ref($locales) eq 'ARRAY';
  if ($expected_locales && !deep_eq($locales, $expected_locales)) {
    push @errors, 'locale_required: application locale order/set differs from desired header';
  }
  my %locale_seen;
  for my $locale (@$locales) {
    my $error = locale_error($locale);
    push @errors, "desired locale $locale: $error" if $error;
    push @errors, "desired duplicate locale $locale" if $locale_seen{$locale}++;
  }
  for my $field (qw(expectedContentRevision expectedStructureRevision)) {
    my $error = revision_error($document->{$field});
    push @errors, "desired $field: $error" if $error;
  }
  my $namespaces = $document->{namespaces};
  return \@errors unless ref($namespaces) eq 'ARRAY';
  my @actual_namespace_names = map { $_->{slug} } @$namespaces;
  if ($expected_namespaces && !deep_eq(\@actual_namespace_names, $expected_namespaces)) {
    my %actual = map { $_ => 1 } @actual_namespace_names;
    for my $namespace (@$expected_namespaces) {
      push @errors, "namespace_required: $namespace" unless $actual{$namespace};
    }
    my %expected = map { $_ => 1 } @$expected_namespaces;
    for my $namespace (@actual_namespace_names) {
      push @errors, "namespace_unknown: $namespace" unless $expected{$namespace};
    }
  }
  my ($previous_namespace, %namespace_seen);
  for my $namespace (@$namespaces) {
    my $slug = $namespace->{slug};
    push @errors, 'desired namespaces are not sorted' if defined($previous_namespace) && $previous_namespace gt $slug;
    push @errors, "desired duplicate namespace $slug" if $namespace_seen{$slug}++;
    $previous_namespace = $slug;
    my ($previous_key, %key_seen);
    for my $key (@{$namespace->{keys} || []}) {
      my $name = $key->{key};
      push @errors, "desired keys are not sorted in $slug" if defined($previous_key) && $previous_key gt $name;
      push @errors, "desired duplicate key $slug/$name" if $key_seen{$name}++;
      $previous_key = $name;
      push @errors, _locale_set_errors($key->{values}, $locales, "$slug/$name values");
    }
  }
  return \@errors;
}

sub ndjson_to_document {
  my ($records, $kind) = @_;
  my @errors;
  return (undef, ['NDJSON has no header']) unless @$records;
  my $header = $records->[0]{value};
  my %kind_names = (
    'desired-state' => ['desired-state-ndjson-header', 'desired-state-ndjson-key'],
    'snapshot' => ['snapshot-ndjson-header', 'snapshot-ndjson-key'],
    'upsert' => ['upsert-ndjson-header', 'upsert-ndjson-item'],
  );
  return (undef, ["unsupported NDJSON document kind $kind"]) unless $kind_names{$kind};
  my ($header_kind, $record_kind) = @{$kind_names{$kind}};
  push @errors, "unexpected NDJSON header kind $header->{kind}" unless $header->{kind} eq $header_kind;
  my $document = { schemaVersion => 1, kind => $kind };
  if ($kind eq 'desired-state') {
    @{$document}{qw(target expectedContentRevision expectedStructureRevision locales)} =
      @{$header}{qw(target expectedContentRevision expectedStructureRevision locales)};
  } elsif ($kind eq 'snapshot') {
    @{$document}{qw(target namespace revisionVector locales)} =
      @{$header}{qw(target namespace revisionVector locales)};
  } else {
    @{$document}{qw(target expectedStructureRevision)} =
      @{$header}{qw(target expectedStructureRevision)};
  }
  my @namespace_names = @{$header->{namespaces} || []};
  my %namespace_index;
  if ($kind ne 'upsert') {
    $document->{namespaces} = [map { { slug => $_, keys => [] } } @namespace_names];
    for my $index (0 .. $#namespace_names) {
      push @errors, "duplicate NDJSON namespace $namespace_names[$index]" if exists $namespace_index{$namespace_names[$index]};
      $namespace_index{$namespace_names[$index]} = $index;
    }
  }
  my ($previous_identity, %record_seen);
  for my $index (1 .. $#$records) {
    my $record = $records->[$index]{value};
    push @errors, "unexpected NDJSON record kind $record->{kind} at record $index"
      unless $record->{kind} eq $record_kind;
    my $identity = $record->{namespace} . "\0" . $record->{key};
    push @errors, "NDJSON records are not sorted at record $index" if defined($previous_identity) && $previous_identity gt $identity;
    push @errors, "duplicate_key: $record->{namespace}/$record->{key}" if $record_seen{$identity}++;
    $previous_identity = $identity;
    if ($kind eq 'upsert') {
      push @{$document->{items} ||= []}, {
        namespace => $record->{namespace}, key => $record->{key},
        values => $record->{values}, baseRevisions => $record->{baseRevisions},
      };
      next;
    }
    my $namespace_index = $namespace_index{$record->{namespace}};
    if (!defined $namespace_index) {
      push @errors, "namespace_unknown: $record->{namespace} at record $index";
      next;
    }
    my $key = { key => $record->{key}, values => $record->{values} };
    $key->{revisions} = $record->{revisions} if $kind eq 'snapshot';
    push @{$document->{namespaces}[$namespace_index]{keys}}, $key;
  }
  $document->{items} ||= [] if $kind eq 'upsert';
  return ($document, \@errors);
}

sub index_snapshot {
  my ($document) = @_;
  my %index;
  for my $namespace (@{$document->{namespaces} || []}) {
    for my $key (@{$namespace->{keys} || []}) {
      $index{$namespace->{slug}}{$key->{key}} = $key;
    }
  }
  return \%index;
}

sub _present {
  my ($key, $locale) = @_;
  return ($key && exists($key->{values}{$locale}) && defined($key->{values}{$locale})) ? 1 : 0;
}

sub diff_exact_replace {
  my ($before, $desired, $desired_payload_hash) = @_;
  my $before_index = index_snapshot($before);
  my $desired_index = index_snapshot($desired);
  my @locales = @{$desired->{locales}};
  my %counts = map { $_ => 0 } qw(createdKeys modifiedKeys deletedKeys createdValues modifiedValues deletedValues missingValues);
  my @change_keys;
  my %namespace_union = map { $_ => 1 } (keys(%$before_index), keys(%$desired_index));
  for my $namespace (sort keys %namespace_union) {
    my %key_union = map { $_ => 1 } (keys(%{$before_index->{$namespace} || {}}), keys(%{$desired_index->{$namespace} || {}}));
    for my $key_name (sort keys %key_union) {
      my $before_key = $before_index->{$namespace}{$key_name};
      my $desired_key = $desired_index->{$namespace}{$key_name};
      my $key_change;
      if (!$before_key && $desired_key) { $key_change = 'created'; $counts{createdKeys}++; }
      elsif ($before_key && !$desired_key) { $key_change = 'deleted'; $counts{deletedKeys}++; }
      elsif ($before_key && $desired_key && !deep_eq($before_key->{values}, $desired_key->{values})) {
        $key_change = 'modified'; $counts{modifiedKeys}++;
      }
      next unless $key_change;
      my @value_changes;
      for my $locale (sort @locales) {
        my $before_present = _present($before_key, $locale);
        my $after_present = _present($desired_key, $locale);
        my $before_value = $before_present ? $before_key->{values}{$locale} : undef;
        my $after_value = $after_present ? $desired_key->{values}{$locale} : undef;
        my $changed = $before_present != $after_present ||
          ($before_present && $after_present && $before_value ne $after_value);
        next unless $changed;
        push @value_changes, { locale => $locale, before => $before_value, after => $after_value };
        if (!$before_present && $after_present) { $counts{createdValues}++; }
        elsif ($before_present && !$after_present) { $counts{deletedValues}++; }
        else { $counts{modifiedValues}++; }
      }
      push @change_keys, {
        namespace => $namespace, key => $key_name,
        keyChange => $key_change, values => \@value_changes,
      };
    }
  }
  for my $namespace (@{$desired->{namespaces} || []}) {
    for my $key (@{$namespace->{keys} || []}) {
      for my $locale (@locales) {
        $counts{missingValues}++ unless _present($key, $locale);
      }
    }
  }
  my $change_set = {
    schemaVersion => 1,
    kind => 'exact-replace-change-set',
    operation => 'applyExactReplace',
    target => $desired->{target},
    base => {
      targetContentRevision => $before->{revisionVector}{contentRevision},
      structureRevision => $desired->{expectedStructureRevision},
      desiredPayloadHash => $desired_payload_hash,
    },
    keys => \@change_keys,
  };
  return ($change_set, \%counts);
}

sub after_errors {
  my ($after, $desired, $before) = @_;
  my @errors = @{snapshot_errors($after)};
  push @errors, 'after target differs from desired target' unless deep_eq($after->{target}, $desired->{target});
  push @errors, 'after locales differ from desired locales' unless deep_eq($after->{locales}, $desired->{locales});
  push @errors, 'after structure revision changed during exact replace'
    unless $after->{revisionVector}{structureRevision} eq $desired->{expectedStructureRevision};
  push @errors, 'after content revision did not advance'
    unless Math::BigInt->new($after->{revisionVector}{contentRevision})->bacmp(
      Math::BigInt->new($before->{revisionVector}{contentRevision})) > 0;
  push @errors, 'after export-structure hash changed without a structure change'
    unless $after->{revisionVector}{exportStructureHash} eq $before->{revisionVector}{exportStructureHash};
  my $after_index = index_snapshot($after);
  my $before_index = index_snapshot($before);
  my $desired_index = index_snapshot($desired);
  my %after_namespaces = map { $_ => 1 } keys %$after_index;
  my %desired_namespaces = map { $_ => 1 } keys %$desired_index;
  for my $namespace (keys %{{%after_namespaces, %desired_namespaces}}) {
    my %after_keys = map { $_ => 1 } keys %{$after_index->{$namespace} || {}};
    my %desired_keys = map { $_ => 1 } keys %{$desired_index->{$namespace} || {}};
    for my $key (keys %{{%after_keys, %desired_keys}}) {
      if (!$after_keys{$key} || !$desired_keys{$key}) {
        push @errors, "after key presence differs at $namespace/$key";
        next;
      }
      my $after_key = $after_index->{$namespace}{$key};
      my $desired_key = $desired_index->{$namespace}{$key};
      push @errors, "after values differ at $namespace/$key"
        unless deep_eq($after_key->{values}, $desired_key->{values});
      my $before_key = $before_index->{$namespace}{$key};
      for my $locale (@{$desired->{locales}}) {
        next unless $before_key;
        my $before_value = $before_key->{values}{$locale};
        my $desired_value = $desired_key->{values}{$locale};
        next unless deep_eq($before_value, $desired_value);
        push @errors, "unchanged value revision moved at $namespace/$key/$locale"
          unless $after_key->{revisions}{$locale} eq $before_key->{revisions}{$locale};
      }
    }
  }
  return \@errors;
}

1;
