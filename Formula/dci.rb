class Dci < Formula
  desc "Cloud Intelligence™ CLI"
  homepage "https://github.com/doitintl/dci-cli"
  version "2.9.2"

  on_macos do
    if Hardware::CPU.arm?
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.2/dci_2.9.2_darwin_arm64.tar.gz"
      sha256 "28ce219f144b751ff4096555bb67a880947496439bfaf4d3ea56d4cd8583521c"
    else
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.2/dci_2.9.2_darwin_amd64.tar.gz"
      sha256 "9d0ac3fc0c611711ebfb76f68fbab946825ff82339d1dd4062b202b2e4403ed5"
    end
  end

  on_linux do
    if Hardware::CPU.arm?
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.2/dci_2.9.2_linux_arm64.tar.gz"
      sha256 "6b3cf05dd53b66e5d384241d32807e5f004465a670f421cc644676e5416a3ce7"
    else
      url "https://github.com/doitintl/dci-cli/releases/download/v2.9.2/dci_2.9.2_linux_amd64.tar.gz"
      sha256 "897ce74f2b2751026e80354a791ce193fcadb5b19911f5dc51cf6e3a011c6ae9"
    end
  end

  def install
    bin.install "dci"
    bash_completion.install "completions/dci.bash" => "dci"
    zsh_completion.install "completions/dci.zsh" => "_dci"
    fish_completion.install "completions/dci.fish"
  end

  test do
    output = shell_output("#{bin}/dci --help")
    assert_match "Cloud Intelligence™", output
  end
end
