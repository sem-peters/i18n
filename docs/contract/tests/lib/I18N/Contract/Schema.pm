package I18N::Contract::Schema;

use strict;
use warnings;
use Exporter qw(import);
use File::Basename qw(dirname);
use File::Spec ();
use Encode qw(encode_utf8);
use JSON::PP ();
use I18N::Contract::Util qw(slurp_json json_type is_integer cjson deep_eq);

our @EXPORT_OK = qw(schema_errors resolve_reference load_schema_file);

my %CACHE;

sub load_schema_file {
  my ($path) = @_;
  my $absolute = File::Spec->rel2abs($path);
  return $CACHE{$absolute} if exists $CACHE{$absolute};
  my $document = slurp_json($absolute);
  $CACHE{$absolute} = $document;
  return $document;
}

sub resolve_reference {
  my ($reference, $current_file) = @_;
  my ($location, $fragment) = $reference =~ /^([^#]*)(?:#(.*))?$/;
  die "Invalid JSON reference $reference" unless defined $location;
  $fragment = '' unless defined $fragment;
  my $file = $location eq ''
    ? File::Spec->rel2abs($current_file)
    : File::Spec->rel2abs($location, dirname(File::Spec->rel2abs($current_file)));
  my $document = load_schema_file($file);
  my $target = $document;
  if ($fragment ne '') {
    die "Only JSON Pointer fragments are supported: $reference" unless $fragment =~ m{^/};
    for my $part (split m{/}, $fragment) {
      next if $part eq '';
      $part =~ s/~1/\//g;
      $part =~ s/~0/~/g;
      if (ref($target) eq 'HASH' && exists $target->{$part}) {
        $target = $target->{$part};
      } elsif (ref($target) eq 'ARRAY' && $part =~ /^\d+$/ && $part < scalar(@$target)) {
        $target = $target->[$part];
      } else {
        die "Unresolved JSON Pointer $reference";
      }
    }
  }
  return ($target, $file, $fragment);
}

sub _type_matches {
  my ($value, $expected) = @_;
  my $actual = json_type($value);
  return 1 if $actual eq $expected;
  return 1 if $expected eq 'number' && $actual eq 'number';
  return 1 if $expected eq 'integer' && is_integer($value);
  return 0;
}

sub _validate {
  my ($value, $schema, $file, $path, $errors) = @_;
  if (JSON::PP::is_bool($schema)) {
    push @$errors, "$path: boolean schema rejected the value" unless $schema;
    return;
  }
  die "Schema at $file is not an object or boolean" unless ref($schema) eq 'HASH';

  if (exists $schema->{'$ref'}) {
    my ($target, $target_file) = resolve_reference($schema->{'$ref'}, $file);
    _validate($value, $target, $target_file, $path, $errors);
  }

  if (exists $schema->{type}) {
    my @expected = ref($schema->{type}) eq 'ARRAY' ? @{$schema->{type}} : ($schema->{type});
    my $matched = grep { _type_matches($value, $_) } @expected;
    if (!$matched) {
      push @$errors, "$path: expected type " . join('|', @expected) . ', got ' . json_type($value);
      return;
    }
  }

  if (exists $schema->{const} && !deep_eq($value, $schema->{const})) {
    push @$errors, "$path: value does not match const";
  }
  if (exists $schema->{enum}) {
    my $matched = grep { deep_eq($value, $_) } @{$schema->{enum}};
    push @$errors, "$path: value is not in enum" unless $matched;
  }

  if (exists $schema->{allOf}) {
    for my $index (0 .. $#{$schema->{allOf}}) {
      _validate($value, $schema->{allOf}[$index], $file, "$path/allOf/$index", $errors);
    }
  }
  if (exists $schema->{anyOf} || exists $schema->{oneOf}) {
    my $keyword = exists $schema->{anyOf} ? 'anyOf' : 'oneOf';
    my $matches = 0;
    for my $branch (@{$schema->{$keyword}}) {
      my @branch_errors;
      _validate($value, $branch, $file, $path, \@branch_errors);
      $matches++ unless @branch_errors;
    }
    if (($keyword eq 'anyOf' && $matches < 1) || ($keyword eq 'oneOf' && $matches != 1)) {
      push @$errors, "$path: $keyword matched $matches branches";
    }
  }
  if (exists $schema->{not}) {
    my @branch_errors;
    _validate($value, $schema->{not}, $file, $path, \@branch_errors);
    push @$errors, "$path: not schema matched" unless @branch_errors;
  }

  my $type = json_type($value);
  if ($type eq 'object') {
    my $properties = $schema->{properties} || {};
    for my $required (@{$schema->{required} || []}) {
      push @$errors, "$path: missing required property $required" unless exists $value->{$required};
    }
    my $count = scalar(keys %$value);
    push @$errors, "$path: too few properties" if exists($schema->{minProperties}) && $count < $schema->{minProperties};
    push @$errors, "$path: too many properties" if exists($schema->{maxProperties}) && $count > $schema->{maxProperties};
    for my $key (keys %$value) {
      if (exists $properties->{$key}) {
        _validate($value->{$key}, $properties->{$key}, $file, "$path/$key", $errors);
      } elsif (exists $schema->{additionalProperties}) {
        my $additional = $schema->{additionalProperties};
        if (JSON::PP::is_bool($additional)) {
          push @$errors, "$path: unknown field $key" unless $additional;
        } else {
          _validate($value->{$key}, $additional, $file, "$path/$key", $errors);
        }
      }
      if (exists $schema->{propertyNames}) {
        my @name_errors;
        _validate($key, $schema->{propertyNames}, $file, "$path/propertyNames", \@name_errors);
        push @$errors, "$path: invalid property name $key (@name_errors)" if @name_errors;
      }
    }
  }

  if ($type eq 'array') {
    my $count = scalar(@$value);
    push @$errors, "$path: too few items" if exists($schema->{minItems}) && $count < $schema->{minItems};
    push @$errors, "$path: too many items" if exists($schema->{maxItems}) && $count > $schema->{maxItems};
    if (exists $schema->{items}) {
      for my $index (0 .. $#$value) {
        _validate($value->[$index], $schema->{items}, $file, "$path/$index", $errors);
      }
    }
    if ($schema->{uniqueItems}) {
      my %seen;
      for my $item (@$value) {
        my $canonical = eval { cjson($item) };
        if (!defined $canonical) {
          push @$errors, "$path: item cannot be canonically compared";
          next;
        }
        push @$errors, "$path: duplicate array item" if $seen{$canonical}++;
      }
    }
  }

  if ($type eq 'string') {
    my $length = length($value);
    push @$errors, "$path: string is too short" if exists($schema->{minLength}) && $length < $schema->{minLength};
    push @$errors, "$path: string is too long" if exists($schema->{maxLength}) && $length > $schema->{maxLength};
    if (exists $schema->{pattern}) {
      my $regex = eval { qr/$schema->{pattern}/ };
      if (!$regex) {
        push @$errors, "$path: invalid schema pattern $schema->{pattern}";
      } elsif ($value !~ $regex) {
        push @$errors, "$path: string does not match pattern";
      }
    }
    if (exists $schema->{maxUtf8Bytes}) {
      my $bytes = Encode::encode_utf8($value);
      push @$errors, "$path: UTF-8 value exceeds $schema->{maxUtf8Bytes} bytes"
        if length($bytes) > $schema->{maxUtf8Bytes};
    }
  }

  if ($type eq 'number') {
    push @$errors, "$path: below minimum" if exists($schema->{minimum}) && $value < $schema->{minimum};
    push @$errors, "$path: above maximum" if exists($schema->{maximum}) && $value > $schema->{maximum};
  }

  if (exists $schema->{maxCanonicalBytes}) {
    my $canonical = eval { cjson($value) };
    if (!defined $canonical) {
      push @$errors, "$path: cannot canonicalize value";
    } elsif (length($canonical) > $schema->{maxCanonicalBytes}) {
      push @$errors, "$path: canonical value exceeds $schema->{maxCanonicalBytes} bytes";
    }
  }
  return;
}

sub schema_errors {
  my ($value, $schema_file) = @_;
  my $absolute = File::Spec->rel2abs($schema_file);
  my $schema = load_schema_file($absolute);
  my @errors;
  _validate($value, $schema, $absolute, '$', \@errors);
  return \@errors;
}

1;
