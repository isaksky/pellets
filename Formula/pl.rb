class Pl < Formula
  desc "Local SQLite task queue for coding agents"
  homepage "https://github.com/isaksky/pellets"
  version "0.7.0"
  license "Apache-2.0"

  depends_on :macos

  if Hardware::CPU.arm?
    url "https://github.com/isaksky/pellets/releases/download/v0.7.0/pellets_0.7.0_darwin_arm64.tar.gz"
    sha256 "4e1f37d9fdca46838c6a52ade7d0243f6207e3e85013e6aba0ec2ecdf6d4422f"
  else
    url "https://github.com/isaksky/pellets/releases/download/v0.7.0/pellets_0.7.0_darwin_amd64.tar.gz"
    sha256 "6c03b95bc3bf352866d2c9c8ddd53e76eebec118b7966e47e3a8324e036955fa"
  end

  def install
    bin.install "pl"
  end

  test do
    assert_equal "pl #{version} (JSON schema 1)", shell_output("#{bin}/pl --version").strip
  end
end
