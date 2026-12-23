package I18N::Contract::Util;

use strict;
use warnings;
use Exporter qw(import);
use B ();
use Digest::SHA ();
use Encode qw(decode encode_utf8 FB_CROAK);
use JSON::PP ();
use Math::BigInt ();
use Storable qw(dclone);
use Time::Local qw(timegm_modern);

our @EXPORT_OK = qw(
  read_bytes decode_json_bytes slurp_json json_type is_integer cjson deep_eq
  sha256_hex sha256 parse_ndjson ndjson_body_hash deep_merge
  ulid_timestamp_ms timestamp_ms format_timestamp_ms revision_error locale_error
  canonical_query_error
);

sub read_bytes {
  my ($path) = @_;
  open my $fh, '<:raw', $path or die "Cannot read $path: $!";
  local $/;
  my $bytes = <$fh>;
  close $fh or die "Cannot close $path: $!";
  return defined($bytes) ? $bytes : '';
}

sub decode_json_bytes {
  my ($bytes) = @_;
  my $text = decode('UTF-8', $bytes, FB_CROAK);
  return JSON::PP->new->decode($text);
}

sub slurp_json {
  my ($path) = @_;
  return decode_json_bytes(read_bytes($path));
}

sub json_type {
  return 'null' unless defined $_[0];
  return 'boolean' if JSON::PP::is_bool($_[0]);
  my $ref = ref($_[0]);
  return 'object' if $ref eq 'HASH';
  return 'array' if $ref eq 'ARRAY';
  return 'string' if $ref ne '';
  my $flags = B::svref_2object(\$_[0])->FLAGS;
  my $numeric = ($flags & B::SVp_IOK()) || ($flags & B::SVp_NOK());
  return 'number' if $numeric && !($flags & B::SVp_POK());
  return 'string';
}

sub is_integer {
  my ($value) = @_;
  return 0 unless json_type($value) eq 'number';
  return 0 unless defined($value) && $value == int($value);
  return abs($value) <= 9007199254740991;
}

sub _quote_cjson_string {
  my ($value) = @_;
  my $out = '"';
  for my $char (split //, $value) {
    my $ord = ord($char);
    if ($char eq '"') { $out .= '\\"'; }
    elsif ($char eq "\\") { $out .= '\\\\'; }
    elsif ($char eq "\b") { $out .= '\\b'; }
    elsif ($char eq "\f") { $out .= '\\f'; }
    elsif ($char eq "\n") { $out .= '\\n'; }
    elsif ($char eq "\r") { $out .= '\\r'; }
    elsif ($char eq "\t") { $out .= '\\t'; }
    elsif ($ord < 0x20) { $out .= sprintf('\\u%04x', $ord); }
    elsif ($ord >= 0xD800 && $ord <= 0xDFFF) { die 'Unpaired UTF-16 surrogate in string'; }
    else { $out .= $char; }
  }
  return encode_utf8($out . '"');
}

sub cjson {
  my ($value) = @_;
  my $type = json_type($value);
  return 'null' if $type eq 'null';
  return ($value ? 'true' : 'false') if $type eq 'boolean';
  return _quote_cjson_string($value) if $type eq 'string';
  if ($type eq 'number') {
    my $flags = B::svref_2object(\$_[0])->FLAGS;
    die 'Floating-point or non-integer number in CJSONv1'
      if !($flags & B::SVp_IOK()) || ($flags & B::SVp_NOK());
    die 'Number outside CJSONv1 safe-integer range' unless is_integer($value);
    return sprintf('%.0f', $value);
  }
  if ($type eq 'array') {
    return '[' . join(',', map { cjson($_) } @$value) . ']';
  }
  if ($type eq 'object') {
    my @parts;
    for my $key (sort { $a cmp $b } keys %$value) {
      die 'Non-ASCII or control object name in contract CJSONv1'
        unless $key =~ /^[\x20-\x7e]*$/;
      push @parts, _quote_cjson_string($key) . ':' . cjson($value->{$key});
    }
    return '{' . join(',', @parts) . '}';
  }
  die "Unsupported CJSONv1 type $type";
}

sub deep_eq {
  my ($left, $right) = @_;
  my $a = eval { cjson($left) };
  my $b = eval { cjson($right) };
  return defined($a) && defined($b) && $a eq $b;
}

sub sha256_hex {
  my ($bytes) = @_;
  return Digest::SHA::sha256_hex($bytes);
}

sub sha256 {
  my ($bytes) = @_;
  return 'sha256:' . sha256_hex($bytes);
}

sub parse_ndjson {
  my ($bytes) = @_;
  die 'NDJSON must not be empty' if $bytes eq '';
  die 'NDJSON requires a final LF' unless $bytes =~ /\n\z/;
  die 'NDJSON CRLF is forbidden' if index($bytes, "\r") >= 0;
  my @lines = split /\n/, $bytes, -1;
  pop @lines;
  die 'NDJSON contains a blank line' if grep { $_ eq '' } @lines;
  my @records;
  for my $line (@lines) {
    my $value = decode_json_bytes($line);
    my $canonical = cjson($value);
    die 'Non-canonical NDJSON record bytes' unless $canonical eq $line;
    push @records, { value => $value, bytes => $line };
  }
  return \@records;
}

sub ndjson_body_hash {
  my ($records) = @_;
  my $hash = Digest::SHA->new(256);
  for my $record (@$records) {
    my $bytes = $record->{bytes};
    $hash->add(pack('N', length($bytes)));
    $hash->add($bytes);
  }
  return 'sha256:' . $hash->hexdigest;
}

sub _clone_value {
  my ($value) = @_;
  return ref($value) ? dclone($value) : $value;
}

sub deep_merge {
  my ($base, $override) = @_;
  my $result = _clone_value($base);
  return _clone_value($override) unless ref($override) eq 'HASH' && ref($result) eq 'HASH';
  for my $key (keys %$override) {
    if (exists $result->{$key} && ref($result->{$key}) eq 'HASH' && ref($override->{$key}) eq 'HASH') {
      $result->{$key} = deep_merge($result->{$key}, $override->{$key});
    } else {
      $result->{$key} = _clone_value($override->{$key});
    }
  }
  return $result;
}

sub ulid_timestamp_ms {
  my ($ulid) = @_;
  die 'Invalid canonical ULID' unless defined($ulid) && $ulid =~ /^[0-7][0-9A-HJKMNP-TV-Z]{25}$/;
  my $alphabet = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';
  my $time = Math::BigInt->new(0);
  for my $char (split //, substr($ulid, 0, 10)) {
    my $index = index($alphabet, $char);
    die 'Invalid ULID character' if $index < 0;
    $time->bmul(32)->badd($index);
  }
  return $time->numify;
}

sub timestamp_ms {
  my ($timestamp) = @_;
  die 'Invalid contract timestamp' unless defined($timestamp) &&
    $timestamp =~ /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})\.(\d{3})Z$/;
  my ($year, $month, $day, $hour, $minute, $second, $ms) = ($1, $2, $3, $4, $5, $6, $7);
  my $epoch = timegm_modern($second, $minute, $hour, $day, $month - 1, $year);
  return $epoch * 1000 + $ms;
}

sub format_timestamp_ms {
  my ($milliseconds) = @_;
  my $epoch = int($milliseconds / 1000);
  my $ms = $milliseconds % 1000;
  my @time = gmtime($epoch);
  return sprintf('%04d-%02d-%02dT%02d:%02d:%02d.%03dZ',
    $time[5] + 1900, $time[4] + 1, $time[3], $time[2], $time[1], $time[0], $ms);
}

sub revision_error {
  my ($revision) = @_;
  return 'revision is not an unsigned decimal string'
    unless defined($revision) && $revision =~ /^(0|[1-9][0-9]*)$/ && length($revision) <= 20;
  my $value = Math::BigInt->new($revision);
  return 'revision exceeds uint64' if $value->bacmp(Math::BigInt->new('18446744073709551615')) > 0;
  return undef;
}

sub locale_error {
  my ($locale) = @_;
  return 'locale is not defined' unless defined($locale);
  return 'locale length is outside 2..95' if length($locale) < 2 || length($locale) > 95;
  my $pattern = qr/^(?:[a-z]{2,3}(?:-[A-Z][a-z]{3})?(?:-(?:[A-Z]{2}|[0-9]{3}))?(?:-(?:[a-z0-9]{5,8}|[0-9][a-z0-9]{3}))*(?:-x(?:-[a-z0-9]{1,8})+)?|x(?:-[a-z0-9]{1,8})+)$/;
  return 'locale does not match the canonical grammar' unless $locale =~ $pattern;
  return 'und is forbidden' if $locale eq 'und';
  return undef if $locale =~ /^x-/;
  my @parts = split /-/, $locale, -1;
  my $private_at;
  for my $index (0 .. $#parts) {
    if ($parts[$index] eq 'x') { $private_at = $index; last; }
  }
  my $core_end = defined($private_at) ? $private_at : scalar(@parts);
  my @core = @parts[0 .. $core_end - 1];
  shift @core;
  shift @core if @core && $core[0] =~ /^[A-Z][a-z]{3}$/;
  shift @core if @core && $core[0] =~ /^(?:[A-Z]{2}|[0-9]{3})$/;
  my %seen;
  for my $variant (@core) {
    return "duplicate locale variant $variant" if $seen{$variant}++;
  }
  return undef;
}

sub canonical_query_error {
  my ($query) = @_;
  return 'query is not an object' unless ref($query) eq 'HASH';
  for my $name (keys %$query) {
    return "invalid query name $name" unless $name =~ /^[a-z][A-Za-z0-9]*$/;
    my $values = $query->{$name};
    return "query $name is not an array" unless ref($values) eq 'ARRAY';
    for my $index (1 .. $#$values) {
      return "query $name values are not sorted" if $values->[$index - 1] gt $values->[$index];
    }
  }
  return undef;
}

1;
