# This repository is its own Homebrew tap; the install command is in the README.
class Mbp < Formula
  desc "Run versioned Metabase instances locally, without Docker"
  homepage "https://github.com/rolodato/metabase-playground"
  head "https://github.com/rolodato/metabase-playground.git", branch: "main"

  depends_on "go" => :build

  def install
    system "go", "build", *std_go_args(output: libexec/"mbp", ldflags: "-s -w")
    # the binary reads these from its own directory, as in package.sh
    libexec.install "config.yml", "log4j2-mbp.xml", "log4j2-stderr.xml"
    bin.install_symlink libexec/"mbp"
  end

  test do
    system bin/"mbp", "--help"
  end
end
