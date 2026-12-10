#!/usr/bin/env ruby
# Verifies that the places a tile property is declared agree:
#   tile/properties/*.yml  <->  tile/base.yml  <->  tile/forms/*.yml
#   tile/jobs/health-monitor.yml manifest  <->  release/jobs/health-monitor/spec
# Reads the kiln source files directly, so it needs neither kiln nor a build.
require 'yaml'

root = File.expand_path('..', __dir__)
tile = File.join(root, 'tile')
load_all = ->(dir) { Dir[File.join(tile, dir, '*.yml')].sort.flat_map { |f| [YAML.load_file(f)].flatten(1) } }

base = File.read(File.join(tile, 'base.yml'))
forms = load_all.call('forms')
blueprints = load_all.call('properties').map { |b| b['name'] }
base_props = base.scan(/\$\( property "([^"]+)" \)/).flatten
base_forms = base.scan(/\$\( form "([^"]+)" \)/).flatten
form_refs = forms.flat_map { |f| f['property_inputs'].map { |i| i['reference'].sub('.properties.', '') } }

manifest_src = YAML.load_file(File.join(tile, 'jobs/health-monitor.yml'))['manifest']
manifest_refs = manifest_src.scan(/\.properties\.(\w+)/).flatten.uniq
manifest = YAML.safe_load(manifest_src.gsub(/\(\(.*?\)\)/, 'x'))
manifest_keys = manifest.flat_map { |k, v| v.is_a?(Hash) ? v.keys.map { |s| "#{k}.#{s}" } : [k] }
spec_keys = YAML.load_file(File.join(root, 'release/jobs/health-monitor/spec'))['properties'].keys

problems = {
  'properties not listed in base.yml' => blueprints - base_props,
  'base.yml lists unknown properties' => base_props - blueprints,
  'forms not listed in base.yml' => forms.map { |f| f['name'] } - base_forms,
  'base.yml lists unknown forms' => base_forms - forms.map { |f| f['name'] },
  'properties not on any form' => blueprints - form_refs,
  'form inputs without a property' => form_refs - blueprints,
  'properties not used in the job manifest' => blueprints - manifest_refs,
  'manifest references without a property' => manifest_refs - blueprints,
  'manifest keys missing from the job spec' => manifest_keys - spec_keys,
  'job spec properties not set by the manifest' => spec_keys - manifest_keys
}.reject { |_, v| v.empty? }

if problems.empty?
  puts "metadata OK (#{blueprints.size} properties)"
else
  problems.each { |what, names| warn "#{what}: #{names.join(', ')}" }
  exit 1
end
