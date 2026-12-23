class AgentBrowserBroker < Formula
  desc "Share a Terminal Browser across AI agent sessions"
  license "MIT"
  depends_on :macos

  # BEGIN RELEASE
  homepage "https://github.com/bobuhiro11/agent-browser-broker"
  version "0.0.1"

  on_arm do
    url "https://github.com/bobuhiro11/agent-browser-broker/releases/download/v0.0.1/agent-browser-broker-darwin-arm64.tar.gz"
    sha256 "2e8b97dfba2a0773c97c0d29add61a6de0805f4d7119ce94f707b40ddbdfae03"
  end

  on_intel do
    url "https://github.com/bobuhiro11/agent-browser-broker/releases/download/v0.0.1/agent-browser-broker-darwin-amd64.tar.gz"
    sha256 "d1d721585dd27dd4d59f30b41e98458dc31d22ed36ce4e31daadf7204e06b961"
  end
  # END RELEASE

  def install
    bin.install "agent-browser-broker"
    pkgshare.install "skills"
  end

  test do
    assert_match "Usage:", shell_output("#{bin}/agent-browser-broker --help")
  end
end
