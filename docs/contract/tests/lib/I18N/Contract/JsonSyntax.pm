package I18N::Contract::JsonSyntax;

use strict;
use warnings;
use Exporter qw(import);
use Encode qw(decode FB_CROAK);
use JSON::PP ();

our @EXPORT_OK = qw(analyze_json_bytes);

my ($text, $position, $length);

sub _skip_ws {
  $position++ while $position < $length && substr($text, $position, 1) =~ /[ \t\r\n]/;
}

sub _string {
  my ($path) = @_;
  die "invalid_json: expected string at $path" unless substr($text, $position, 1) eq '"';
  my $start = $position++;
  while ($position < $length) {
    my $char = substr($text, $position, 1);
    if ($char eq '"') {
      $position++;
      my $token = substr($text, $start, $position - $start);
      return JSON::PP->new->decode($token);
    }
    if ($char eq "\\") {
      $position += 2;
      if (substr($text, $position - 1, 1) eq 'u') { $position += 4; }
      next;
    }
    $position++;
  }
  die "invalid_json: unterminated string at $path";
}

sub _value;

sub _object {
  my ($path) = @_;
  $position++;
  _skip_ws();
  if (substr($text, $position, 1) eq '}') { $position++; return; }
  my %seen;
  while ($position < $length) {
    _skip_ws();
    my $key = _string("$path/<key>");
    die "duplicate_key: $path/$key" if exists $seen{$key};
    $seen{$key} = 1;
    _skip_ws();
    die "invalid_json: expected colon at $path/$key" unless substr($text, $position, 1) eq ':';
    $position++;
    _skip_ws();
    _value("$path/$key");
    _skip_ws();
    my $delimiter = substr($text, $position, 1);
    if ($delimiter eq ',') { $position++; next; }
    if ($delimiter eq '}') { $position++; return; }
    die "invalid_json: expected object delimiter at $path/$key";
  }
  die "invalid_json: unterminated object at $path";
}

sub _array {
  my ($path) = @_;
  $position++;
  _skip_ws();
  if (substr($text, $position, 1) eq ']') { $position++; return; }
  my $index = 0;
  while ($position < $length) {
    _skip_ws();
    _value("$path/$index");
    $index++;
    _skip_ws();
    my $delimiter = substr($text, $position, 1);
    if ($delimiter eq ',') { $position++; next; }
    if ($delimiter eq ']') { $position++; return; }
    die "invalid_json: expected array delimiter at $path/$index";
  }
  die "invalid_json: unterminated array at $path";
}

sub _value {
  my ($path) = @_;
  _skip_ws();
  my $char = substr($text, $position, 1);
  return _object($path) if $char eq '{';
  return _array($path) if $char eq '[';
  return _string($path) if $char eq '"';
  my $remaining = substr($text, $position);
  if ($remaining =~ /^(?:true|false|null|-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?)/) {
    $position += length($&);
    return;
  }
  die "invalid_json: expected value at $path";
}

sub _check_duplicates {
  my ($json_text) = @_;
  ($text, $position, $length) = ($json_text, 0, length($json_text));
  _value('$');
  _skip_ws();
  die 'invalid_json: trailing content' unless $position == $length;
}

sub analyze_json_bytes {
  my ($bytes) = @_;
  my $json_text = eval { decode('UTF-8', $bytes, FB_CROAK) };
  return (undef, 'invalid_json', 'invalid UTF-8: ' . $@) if $@;
  my $value = eval { JSON::PP->new->decode($json_text) };
  return (undef, 'invalid_json', "malformed JSON: $@") if $@;
  my $valid = eval { _check_duplicates($json_text); 1 };
  if (!$valid) {
    my $message = $@ || 'invalid JSON';
    my $code = $message =~ /^duplicate_key:/ ? 'duplicate_key' : 'invalid_json';
    return (undef, $code, $message);
  }
  return ($value, undef, undef);
}

1;
