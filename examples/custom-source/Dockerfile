FROM pulumi/pulumi:3.282.0-nonroot@sha256:fe78bcf582db5358b484a01bc8d9f499efff98a6db2b5bf5b945438ec06ba820

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py