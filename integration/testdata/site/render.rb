#!/usr/bin/env ruby
require "cgi"

def render(markdown)
  blocks = markdown.strip.split(/\n\n+/)
  title = CGI.escapeHTML(blocks.first.delete_prefix("# "))
  body = blocks.map do |block|
    heading = block.match(/\A(\#{1,3}) (.+)\z/)
    tag = heading ? "h#{heading[1].size}" : "p"
    text = CGI.escapeHTML(heading ? heading[2] : block)
    "<#{tag}>#{text.gsub(/\*\*(.+?)\*\*/, '<strong>\1</strong>')}</#{tag}>"
  end
  ["<!doctype html>", "<title>#{title}</title>", *body].join("\n")
end
