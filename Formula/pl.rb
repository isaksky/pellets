class Pl < Formula
  desc "Local SQLite task queue for coding agents"
  homepage "https://github.com/isaksky/pellets"
  version "0.7.0"
  license "Apache-2.0"

  depends_on :macos

  if Hardware::CPU.arm?
    url "https://github.com/isaksky/pellets/releases/download/v0.7.0/pellets_0.7.0_darwin_arm64.tar.gz"
    sha256 "776e475b275eeced2bd5331f8bad5a95e86bfc99c66455176808297c3d8bc6c8"
  else
    url "https://github.com/isaksky/pellets/releases/download/v0.7.0/pellets_0.7.0_darwin_amd64.tar.gz"
    sha256 "bea1e7c470d5b26a848c46c5629300f37add8aaea94ff44c389e6890ebaf3f0b"
  end

  def install
    bin.install "pl"
  end

  test do
    assert_equal "pl #{version} (JSON schema 1)", shell_output("#{bin}/pl --version").strip
  end
end
