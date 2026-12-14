

abort "Usage: sitegen PAGE.md" unless ARGV.size == 1
puts render(File.read(ARGV.first))
