class AgentBrowserBroker < Formula
  desc "Share a Terminal Browser across AI agent sessions"
  license "MIT"
  depends_on :macos

  # BEGIN RELEASE
  # The first release workflow supplies the stable version and archive checksums.
  # END RELEASE

  def install
    bin.install "agent-browser-broker"
    pkgshare.install "skills"
  end

  test do
    assert_match "Usage:", shell_output("#{bin}/agent-browser-broker --help")
  end
end
